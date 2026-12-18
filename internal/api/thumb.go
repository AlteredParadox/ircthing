// ircthing — a self-hosted, always-connected web IRC client.
// Copyright (C) 2026 AlteredParadox
//
// This program is free software: you can redistribute it and/or modify it
// under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.
//
// This program is distributed in the hope that it will be useful, but WITHOUT
// ANY WARRANTY; without even the implied warranty of MERCHANTABILITY or
// FITNESS FOR A PARTICULAR PURPOSE. See the GNU Affero General Public License
// for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.

package api

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	_ "image/gif" // register the GIF decoder (first frame only)
	"image/jpeg"
	"image/png"
	"net/http"
	"time"

	_ "golang.org/x/image/webp" // register the WebP decoder (see the VP8L restriction below)
)

// thumbUnpreviewableHeader flags an error response where we DID fetch a real
// image but decline to inline it. The client renders a small, PERMANENT
// "open original" fallback card instead of a blank (matching how The Lounge
// handles un-inlineable images) and never retries, so the header must only
// appear when the target really is an image. The three failure shapes at the
// decode gate, and their outcomes:
//   - real image over budget — body over the 10 MiB fetch cap, declared
//     area/bit depth over the decode-memory budget, or a re-encode over the
//     serving cap: header SET ("too-large") → fallback card;
//   - lossless (VP8L) WebP — a real image we deliberately refuse to decode
//     (see webpUsesVP8L): header SET → fallback card, the better outcome for
//     a genuine image;
//   - undecodable body — an image content type over bytes image.DecodeConfig
//     rejects (junk, or a format we ship no decoder for): header ABSENT →
//     the client stays blank, same as a dead link or a non-image, so a
//     hostile origin can't buy a persistent card with junk bytes.
//
// The value is a short reason ("too-large") the client may surface.
const (
	thumbUnpreviewableHeader = "X-Thumb-Unpreviewable"
	// thumbUnpreviewableTooLarge is the one reason value currently emitted,
	// covering every over-budget shape above. Clients match on this exact
	// text; keep it stable.
	thumbUnpreviewableTooLarge = "too-large"
)

// Image thumbnails: fetch an image through the proxy, downscale it
// server-side, and serve a small re-encoded version so the browser never
// pulls full-size remote images and memory stays bounded. Supported
// formats are JPEG/PNG/GIF (standard library) and WebP (golang.org/x/image,
// pure-Go, CGO-free); anything else returns 415 and the client shows no
// thumbnail.
//
// WebP is restricted to LOSSY VP8: the x/image VP8L (lossless) decoder's
// peak memory is driven by encoded METADATA, not pixel area — see
// webpUsesVP8L — so VP8L bodies (and VP8L-compressed ALPH alpha chunks)
// are rejected outright rather than admitted under the per-pixel model.
// What remains — lossy VP8, optionally with an UNCOMPRESSED ALPH chunk —
// decodes to YCbCr/NYCbCrA, well under 4 B/px, so it needs no decode-cost
// surcharge. Animated WebP (ANIM/ANMF) is not decoded by x/image/webp at
// all; only a static frame layout parses, so animations 415 like any other
// undecodable body.

const (
	maxImageBytes = 10 * 1024 * 1024
	thumbMaxDim   = 400
	// maxDecodeBytes caps the modeled decode memory to defuse decompression
	// bombs (a small file can declare enormous dimensions) AND deep bit depths
	// (16-bit images are 8 bytes/pixel). The per-pixel model (bytesPerPixel plus
	// the progressive-JPEG, RGB/Adobe-JPEG, and Adam7-PNG surcharges in
	// decodableFormat) charges every buffer the std-lib decoder holds LIVE AT
	// ONCE, so this genuinely bounds the peak decode allocation — ~36 MB is
	// 9 MP for a plain YCbCr JPEG / non-interlaced PNG (4 B/px), ~4.5 MP for the
	// coexisting-copy cases (8 B/px). Serialized by mediaSlots (=1), so the
	// process-wide media peak is one decode (<=36 MB) + the <=10 MB body.
	maxDecodeBytes = 36 * 1024 * 1024
	// maxImageDim caps each declared dimension. Defense in depth: it keeps
	// the decoded-size multiplication below (per-dimension <= 65535, x8 bpp
	// = well under int64) from ever overflowing and wrapping past
	// maxDecodeBytes. Go's own DecodeConfig already rejects dimensions whose
	// byte product overflows ("dimension overflow"), so this is belt-and-
	// suspenders and rejects absurd (but Go-accepted, e.g. 100000^2) dims
	// before the area math. 65535 admits every realistic image.
	maxImageDim   = 65535
	maxThumbCache = 128
	// maxThumbCacheEntry bounds a single cached thumbnail. 128 entries x
	// 48 KiB ~ 6 MiB worst-case resident cache — a small fraction of the
	// 72 MiB RSS target — vs ~64 MiB at the old 512 KiB per-entry cap.
	// Real 400px thumbnails re-encode to well under this.
	maxThumbCacheEntry = 48 * 1024
)

type thumbResult struct {
	contentType string
	data        []byte
}

// bytesPerPixel estimates a decoded image's per-pixel cost from its
// color model: 16-bit models decode to 8 bytes/pixel, everything else to
// at most 4. Used to bound decoded memory, not just pixel count.
func bytesPerPixel(m color.Model) int64 {
	switch m {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		return 8
	case color.CMYKModel:
		// Go's JPEG decoder holds the YCbCr planes (3 B/px) + blackPix (1 B/px)
		// AND a separate CMYK result (4 B/px) live simultaneously during
		// applyBlack — an ~8 B/px peak, double the output bitmap. Modeling it as
		// 4 let a max-dimension CMYK JPEG pass the check yet decode near 72 MiB.
		return 8
	default:
		return 4
	}
}

// isProgressiveJPEG reports whether b is a progressive JPEG (SOF2). It walks
// the marker segments of the header rather than substring-scanning for
// 0xFFC2 (which would false-positive inside entropy-coded data), stopping at
// the first scan (SOS) by which point any frame header has appeared.
func isProgressiveJPEG(b []byte) bool {
	if len(b) < 2 || b[0] != 0xFF || b[1] != 0xD8 { // SOI
		return false
	}
	for i := 2; i+1 < len(b); {
		if b[i] != 0xFF { // not at a marker: resync
			i++
			continue
		}
		marker := b[i+1]
		if marker == 0xFF { // fill byte
			i++
			continue
		}
		i += 2
		switch {
		case marker == 0x00:
			// Not a marker: the decoder reads "\xff\x00" between segments
			// as stray data and carries on (image/jpeg reader.go, "Treat
			// \xff\x00 as extraneous data"). This scan reads a header the
			// way the decoder does, so the two agree on what the file is.
			continue
		case marker == 0xC2: // SOF2: progressive
			return true
		case marker == 0xDA: // SOS: entropy data begins, no frame header past here
			return false
		case marker == 0x01 || (marker >= 0xD0 && marker <= 0xD9):
			// TEM / RSTn / SOI / EOI: standalone, no length payload
			continue
		default: // segment carrying a 2-byte length
			next := skipSegment(b, i)
			if next < 0 {
				return false
			}
			i = next
		}
	}
	return false
}

// skipSegment returns the index just past a marker segment's length-prefixed
// payload starting at i, or -1 if the 2-byte length is missing or invalid.
func skipSegment(b []byte, i int) int {
	if i+1 >= len(b) {
		return -1
	}
	segLen := int(b[i])<<8 | int(b[i+1])
	if segLen < 2 {
		return -1
	}
	return i + segLen
}

// isAdam7PNG reports whether a PNG body is Adam7-interlaced (IHDR interlace
// byte == 1). Go's PNG decoder holds the full destination image AND the current
// pass image at once, so an interlaced PNG needs an extra copy charged. The
// interlace byte sits at a fixed offset: 8 (signature) + 4 (IHDR length) +
// 4 ("IHDR") + 12 (width/height/depth/colortype/compression/filter) = 28.
func isAdam7PNG(b []byte) bool {
	return len(b) >= 29 && b[28] == 1
}

// jpegDecodesToRGBA reports whether Go decodes a 3-component JPEG to RGBA (isRGB):
// one carrying an Adobe APP14 marker with transform 0 (RGB). Go then allocates an
// RGBA result WHILE the component planes are still live (~2x). DecodeConfig stops
// at the first scan and so can MISS an APP14 placed AFTER it — its ColorModel is
// therefore NOT authoritative — so scan the WHOLE file. An APP14 marker
// (0xFF 0xEE) can't occur in entropy-coded data (a data 0xFF is byte-stuffed to
// 0xFF 0x00), so any occurrence is a real marker; a rare non-marker false match
// only over-charges, which is safe.
func jpegDecodesToRGBA(b []byte) bool {
	for base := 0; ; {
		rel := bytes.Index(b[base:], []byte{0xFF, 0xEE})
		if rel < 0 {
			return false
		}
		i := base + rel
		// Adobe APP14 payload: "Adobe"(5) version(2) flags0(2) flags1(2)
		// transform(1); transform 0 == RGB. (i+2..i+3 is the segment length.)
		if i+4+12 <= len(b) && string(b[i+4:i+9]) == "Adobe" && b[i+4+11] == 0 {
			return true
		}
		base = i + 2
	}
}

// webpUsesVP8L reports whether a WebP body carries a VP8L (lossless)
// bitstream — as its image chunk or as a VP8L-COMPRESSED ALPH alpha chunk.
// Both are rejected: the x/image VP8L decoder's peak allocation is chosen
// by encoded metadata, not by the declared pixel area the per-pixel model
// charges. A 16-bit Huffman-group index in the bitstream makes
// vp8l.decodeHuffmanGroups allocate up to 65,536 groups × 5 trees
// (~536 B/tree) ≈ 167 MiB up front (x/image v0.44.0 vp8l/decode.go:296,
// huffman.go:46) — independent of DecodeConfig's dimensions and far past
// the deploy unit's MemoryMax. VP8L color transforms and compressed alpha
// exceed the model too, less dramatically. Until the decoder bounds its
// Huffman groups upstream, lossless WebP is refused (415 with the
// unpreviewable header — the client offers the original); plain lossy
// VP8 — the dominant CDN form — still thumbnails.
//
// RIFF layout (the caller already validated the header via DecodeConfig):
// "RIFF" len "WEBP", then chunks of fourCC + LE32 length + payload + pad.
// An ALPH payload's first byte holds the compression method in its low two
// bits; 1 means VP8L-compressed (x/image webp/decode.go readAlpha).
func webpUsesVP8L(body []byte) bool {
	if len(body) < 12 || string(body[0:4]) != "RIFF" || string(body[8:12]) != "WEBP" {
		return false // not RIFF/WebP; the decoder rejects it on its own
	}
	for off := int64(12); off+8 <= int64(len(body)); {
		id := string(body[off : off+4])
		n := int64(binary.LittleEndian.Uint32(body[off+4 : off+8]))
		switch id {
		case "VP8L":
			return true
		case "ALPH":
			if off+8 < int64(len(body)) && body[off+8]&0x03 == 1 {
				return true
			}
		}
		off += 8 + n + (n & 1) // chunks are padded to even lengths
	}
	return false
}

// decodeVerdict classifies a fetched body at the thumbnail decode gate. The
// distinction matters because only decodeRefused earns the unpreviewable
// header (see thumbUnpreviewableHeader): a refused body is a REAL image the
// client should offer via an "open original" card, while an undecodable body
// is not an image as far as we can tell and must stay blank.
type decodeVerdict int

const (
	decodeOK       decodeVerdict = iota
	decodeNotImage               // image.DecodeConfig failed: no decoder recognizes the body
	decodeRefused                // real image (header parsed) we decline to decode: over budget, or VP8L
)

// decodableFormat validates that body is an image we are willing to fully
// decode within maxDecodeBytes, returning its format and a verdict:
// decodeNotImage when the header is unreadable by every registered decoder,
// decodeRefused when the header parsed but the dimensions are out of range,
// the modeled decode would exceed the memory cap, or the body is lossless
// (VP8L) WebP. Bounding decoded BYTES (not just pixels) matters: a
// 16-bit-depth image decodes to 8 bytes/pixel (RGBA64/NRGBA64/Gray16),
// double the assumed 4, so a pixel-only cap would let it use twice the
// intended memory.
func decodableFormat(body []byte) (format string, verdict decodeVerdict) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		return "", decodeNotImage
	}
	// The dimension caps are checked FIRST (short-circuit) so the byte
	// product below can never overflow int64.
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxImageDim || cfg.Height > maxImageDim {
		return "", decodeRefused
	}
	// Lossless (VP8L) WebP escapes the per-pixel decode model entirely —
	// see webpUsesVP8L — so it is refused before any decode.
	if format == "webp" && webpUsesVP8L(body) {
		return "", decodeRefused
	}
	// Per-pixel decode cost is the output bitmap PLUS, for a progressive
	// JPEG, the decoder's full up-front DCT coefficient allocation: image/jpeg
	// holds ~256 bytes per 8x8 block per component (~12 bytes/pixel at 4:4:4),
	// entirely separate from the result. Modeling only the output bitmap lets
	// a small progressive JPEG blow past maxDecodeBytes at image.Decode time.
	perPixel := decodePerPixel(format, cfg.ColorModel, body)
	// A JPEG decoder allocates its planes/coefficients on MCU boundaries (up to
	// 16 px for 4:2:0), so round each dimension up to 16 — a boundary image
	// otherwise decodes slightly (~1-2 MiB) above the area-based estimate.
	w, h := int64(cfg.Width), int64(cfg.Height)
	if format == "jpeg" {
		w = (w + 15) &^ 15
		h = (h + 15) &^ 15
	}
	if w*h*perPixel > maxDecodeBytes {
		return "", decodeRefused
	}
	return format, decodeOK
}

// decodePerPixel estimates the per-pixel cost of decoding, charging EVERY buffer
// the std-lib decoder holds live at once so maxDecodeBytes bounds the real peak:
// the output bitmap (bytesPerPixel) plus the format-specific surcharges below.
func decodePerPixel(format string, model color.Model, body []byte) int64 {
	perPixel := bytesPerPixel(model)
	switch format {
	case "jpeg":
		perPixel += jpegDecodeSurcharge(model, body)
	case "png":
		// Interlaced PNG: the full destination image plus the current pass image
		// coexist. Charge a full extra copy (conservative — the largest pass is
		// ~half) so a max-dimension Adam7 PNG can't decode past the cap.
		if isAdam7PNG(body) {
			perPixel += bytesPerPixel(model)
		}
	}
	return perPixel
}

// jpegDecodeSurcharge is the extra per-pixel memory a JPEG decode holds beyond
// the output bitmap: progressive coefficients, and — for an RGB/Adobe JPEG — the
// component planes that stay live while the RGBA result is built.
func jpegDecodeSurcharge(model color.Model, body []byte) int64 {
	var extra int64
	if isProgressiveJPEG(body) {
		// ~4 B/px of full-res coefficient storage PER COMPONENT (256 B per 8x8
		// block / 64 px). 3 components for YCbCr, 4 for CMYK/YCCK.
		comps := int64(3)
		if model == color.CMYKModel {
			comps = 4
		}
		extra += 4 * comps
	}
	// A 3-component JPEG Go decodes to RGBA holds the component planes AND the
	// RGBA result live at once — charge the coexisting planes (~4 B/px on top of
	// the RGBA output). Go decodes to RGBA in two cases, distinguished by what
	// DecodeConfig can see:
	//   - It already reports RGBAModel — either the SOF component IDs are 'R','G','B'
	//     (no Adobe marker needed) or an Adobe APP14 sits before the first scan.
	//     Charge unconditionally; DecodeConfig is authoritative here.
	//   - It reports YCbCrModel but a *late* Adobe APP14 (after the first SOS, which
	//     DecodeConfig stops at) still flips the full decode to RGBA. DecodeConfig
	//     misses it, so scan the whole file for the marker.
	// Empirically verified against image/jpeg (all four cases). A plain YCbCr JPEG
	// (no marker, IDs 1/2/3) gets no surcharge, keeping its 9 MP budget.
	if model == color.RGBAModel || (model == color.YCbCrModel && jpegDecodesToRGBA(body)) {
		extra += 4
	}
	return extra
}

func (s *Server) handleThumb(w http.ResponseWriter, r *http.Request) {
	if !s.previewsEnabled() {
		http.Error(w, "previews disabled", http.StatusForbidden)
		return
	}
	target, net, ok := mediaRequest(w, r)
	if !ok {
		return
	}
	// Bind the rest of this request to the session: the slot wait, the fetch
	// and the decode below all outlive the router's single requireAuth check,
	// and must not continue past a logout or password rotation.
	ctx, release, ok := s.sessionScopedContext(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	defer release()
	ck := net + "\x00" + target
	if t, ok := s.thumbCache.get(ck); ok {
		writeThumb(w, t)
		return
	}

	// One request-wide slot covers the whole memory-heavy span — the
	// 10 MiB body fetch, the decode, and the re-encode — so in-flight
	// bytes and bitmaps are bounded together, not just the decode.
	if !s.acquireMedia(ctx) {
		http.Error(w, "busy, retry later", http.StatusServiceUnavailable)
		return
	}
	defer s.releaseMedia()
	// Re-check the cache: another request for the same target may have populated
	// it while we waited for the slot, so we needn't refetch AND redecode it.
	if t, ok := s.thumbCache.get(ck); ok {
		writeThumb(w, t)
		return
	}
	// Re-check after the slot wait: previews may have been disabled while this
	// request was parked, and it must not fetch after that.
	if !s.previewsEnabled() {
		http.Error(w, "previews disabled", http.StatusForbidden)
		return
	}
	// Resolve egress AFTER the wait so a proxy/tunnel configured on the network
	// while we were parked is honored (a stale direct resolution would leak the
	// IP). A nil fetcher means the egress is UNRESOLVABLE (unknown/deleted network
	// or unparseable proxy) — fail closed, 502 (see egressForNetwork).
	f := s.imageFetcherForNetwork(ctx, net)
	if f == nil {
		http.Error(w, "thumbnail unavailable", http.StatusBadGateway)
		return
	}
	start := time.Now()
	ct, _, body, err := f.get(ctx, target)
	if err != nil {
		thumbFetchFailed(w, target, start, err)
		return
	}
	if !isImageType(ct) && !isImageType(http.DetectContentType(body)) {
		logMedia("thumb", target, start, mediaLogResult{event: "reject", class: "not_image", bytes: len(body), httpStatus: 415})
		http.Error(w, "not an image", http.StatusUnsupportedMediaType)
		return
	}

	// Reject oversized decodes from the cheap header read, before
	// committing to a full decode. (The concrete format no longer drives the
	// re-encode — encodeThumb keys on actual opacity — so only the gate matters.)
	switch _, verdict := decodableFormat(body); verdict {
	case decodeNotImage:
		// The type gate above passes on the DECLARED content type alone, so an
		// image content type over junk bytes lands here. Not a real image as
		// far as we can tell: no unpreviewable hint — the client stays blank
		// rather than rendering a permanent "open original" card for junk.
		logMedia("thumb", target, start, mediaLogResult{event: "reject", class: "undecodable", bytes: len(body), httpStatus: 415})
		http.Error(w, "not an image", http.StatusUnsupportedMediaType)
		return
	case decodeRefused:
		// Real image, but its declared pixel area (or a lossless-WebP bitstream)
		// exceeds the decode-memory budget — offer the original instead of a blank.
		w.Header().Set(thumbUnpreviewableHeader, thumbUnpreviewableTooLarge)
		logMedia("thumb", target, start, mediaLogResult{event: "reject", class: "decode_budget", bytes: len(body), httpStatus: 415, unpreviewable: true})
		http.Error(w, "unsupported image", http.StatusUnsupportedMediaType)
		return
	}

	src, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		logMedia("thumb", target, start, mediaLogResult{event: "reject", class: "decode", httpStatus: 415})
		http.Error(w, "decode failed", http.StatusUnsupportedMediaType)
		return
	}

	out := thumbnail(src, thumbMaxDim)
	res, err := encodeThumb(out)
	if err != nil {
		logMedia("thumb", target, start, mediaLogResult{event: "error", class: "encode", httpStatus: 500})
		http.Error(w, "encode failed", http.StatusInternalServerError)
		return
	}
	// Hard SERVING cap, not just cache admission: the browser's thumbnail cache
	// is bounded by count, not bytes, so serving an oversized thumbnail (a
	// high-entropy 400×400 re-encode can reach ~640 KB) would let it bloat far
	// past the intended budget. Refuse it — the client falls back to no
	// thumbnail, exactly as it does for any thumb failure — which keeps browser
	// blob residency at count × maxThumbCacheEntry.
	if len(res.data) > maxThumbCacheEntry {
		w.Header().Set(thumbUnpreviewableHeader, thumbUnpreviewableTooLarge)
		logMedia("thumb", target, start, mediaLogResult{event: "reject", class: "encoded_size", bytes: len(res.data), capBytes: maxThumbCacheEntry, httpStatus: 413, unpreviewable: true})
		http.Error(w, "thumbnail too large", http.StatusRequestEntityTooLarge)
		return
	}
	logMedia("thumb", target, start, mediaLogResult{event: "ok", class: "thumbnail", bytes: len(body), outputBytes: len(res.data)})
	s.thumbCache.put(ck, res)
	writeThumb(w, res)
}

// thumbFetchFailed classifies a failed thumbnail fetch: TRANSIENT (WireGuard
// tunnel still warming up, upstream 5xx) → 503 so the client retries;
// PERMANENT (bad/blocked URL, body over the 10 MiB cap, upstream 4xx) → 502
// so it caches the failure instead of re-downloading up to ~10 MiB per retry
// to the same end. Fail closed either way: no direct fetch.
func thumbFetchFailed(w http.ResponseWriter, target string, start time.Time, err error) {
	// A body over the 10 MiB fetch cap is a real image we simply won't
	// download in full — flag it unpreviewable so the client offers the
	// original rather than blanking. (Still 502: permanent, don't retry.)
	if errors.Is(err, errTooLarge) {
		w.Header().Set(thumbUnpreviewableHeader, thumbUnpreviewableTooLarge)
		logMedia("thumb", target, start, mediaLogResult{event: "fetch_error", class: "too_large", httpStatus: 502, unpreviewable: true})
		http.Error(w, "image too large", http.StatusBadGateway)
		return
	}
	if fetchErrorRetryable(err) {
		logMedia("thumb", target, start, mediaLogResult{event: "fetch_error", class: mediaErrorClass(err), retryable: true, httpStatus: 503})
		http.Error(w, "thumbnail fetch failed", http.StatusServiceUnavailable)
	} else {
		logMedia("thumb", target, start, mediaLogResult{event: "fetch_error", class: mediaErrorClass(err), httpStatus: 502})
		http.Error(w, "thumbnail unavailable", http.StatusBadGateway)
	}
}

func writeThumb(w http.ResponseWriter, t thumbResult) {
	w.Header().Set("Content-Type", t.contentType)
	// 30 min, matching the server-side thumbCache TTL. A longer browser cache
	// (was 1 day) would keep a redacted image's thumbnail reachable in the
	// browser long after the server purged it. private: never proxy-cacheable.
	w.Header().Set("Cache-Control", "private, max-age=1800")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(t.data)
}

// encodeThumb re-encodes a downscaled thumbnail, choosing the format by ACTUAL
// transparency, not source format. A non-opaque image needs PNG (a WebP ALPH
// chunk decodes to NYCbCrA, and JPEG would render its transparency as
// dark/black); a fully-opaque one takes JPEG, which is far more compact. This
// matters: keying on the source format sent every gif/png through PNG, and a
// rich opaque 400 px frame (e.g. an opaque animated GIF) re-encodes to ~250 KiB
// of PNG — over the serving cap (maxThumbCacheEntry), which blanked the
// thumbnail — versus ~24 KiB as JPEG. If a genuinely transparent image's PNG
// still exceeds the cap, flatten it to JPEG anyway: a lossy preview (its
// transparency dropped) beats serving nothing.
func encodeThumb(img image.Image) (thumbResult, error) {
	if !imageOpaque(img) {
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return thumbResult{}, err
		}
		if buf.Len() <= maxThumbCacheEntry {
			return thumbResult{contentType: "image/png", data: buf.Bytes()}, nil
		}
		// PNG too large even for a transparent image — fall through to JPEG.
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}); err != nil {
		return thumbResult{}, err
	}
	return thumbResult{contentType: "image/jpeg", data: buf.Bytes()}, nil
}

// imageOpaque reports whether img is fully opaque. Every image type our
// decoders produce implements Opaque(); an unknown type conservatively
// counts as transparent (PNG is always correct, just larger).
func imageOpaque(img image.Image) bool {
	if o, ok := img.(interface{ Opaque() bool }); ok {
		return o.Opaque()
	}
	return false
}

// thumbnail downscales src so its longest side is at most maxDim,
// preserving aspect ratio. Images already within bounds are returned
// unchanged (we never upscale). Downscaling uses box averaging: each
// destination pixel is the mean of the source pixels it covers, which
// visits every source pixel about once — O(src) and good enough for
// thumbnails without pulling in an image library.
func thumbnail(src image.Image, maxDim int) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= maxDim && sh <= maxDim {
		return src
	}
	dw, dh := sw, sh
	if sw >= sh {
		dw, dh = maxDim, max(1, sh*maxDim/sw)
	} else {
		dw, dh = max(1, sw*maxDim/sh), maxDim
	}

	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for dy := 0; dy < dh; dy++ {
		sy0 := b.Min.Y + dy*sh/dh
		sy1 := b.Min.Y + (dy+1)*sh/dh
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		for dx := 0; dx < dw; dx++ {
			sx0 := b.Min.X + dx*sw/dw
			sx1 := b.Min.X + (dx+1)*sw/dw
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			dst.Set(dx, dy, boxAverage(src, sx0, sx1, sy0, sy1))
		}
	}
	return dst
}

// boxAverage returns the mean color of the source rectangle
// [sx0,sx1) × [sy0,sy1), in 16-bit channels.
func boxAverage(src image.Image, sx0, sx1, sy0, sy1 int) color.RGBA64 {
	var r, g, b, a, n uint64
	for sy := sy0; sy < sy1; sy++ {
		for sx := sx0; sx < sx1; sx++ {
			cr, cg, cb, ca := src.At(sx, sy).RGBA() // 16-bit channels
			r, g, b, a, n = r+uint64(cr), g+uint64(cg), b+uint64(cb), a+uint64(ca), n+1
		}
	}
	if n == 0 {
		n = 1
	}
	return color.RGBA64{R: uint16(r / n), G: uint16(g / n), B: uint16(b / n), A: uint16(a / n)}
}
