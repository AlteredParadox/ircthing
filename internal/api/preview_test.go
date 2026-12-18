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
	"strings"
	"testing"
	"unsafe"
)

// parseHeadMeta must bound the work a hostile page controls: an oversized
// tag (an unterminated <meta can match up to the whole body) is skipped, and
// attributes past maxMetaAttrs are ignored — unbounded attribute stuffing
// used to materialize six strings per attribute (~30 MiB for one 1 MiB tag).
// Normal-sized tags keep working around both caps.
func TestParseHeadMetaCaps(t *testing.T) {
	// An over-limit tag is skipped entirely, without disturbing later tags.
	big := `<meta name="description" content="evil ` + strings.Repeat("x", maxMetaTagBytes) + `">`
	doc := big + `<meta property="og:title" content="Kept">`
	meta := parseHeadMeta(doc)
	if meta["description"] != "" {
		t.Fatalf("oversized tag was parsed: %.60q", meta["description"])
	}
	if meta["og:title"] != "Kept" {
		t.Fatalf("tag after an oversized one lost: %+v", meta)
	}

	// Attribute stuffing: keys buried past maxMetaAttrs are never parsed.
	var b strings.Builder
	b.WriteString(`<meta `)
	for i := 0; i < maxMetaAttrs+8; i++ {
		b.WriteString(`a="b" `)
	}
	b.WriteString(`property="og:title" content="Buried">`)
	if meta := parseHeadMeta(b.String()); meta["og:title"] != "" {
		t.Fatalf("attribute cap not applied: %+v", meta)
	}
	// A real-world tag (a handful of attributes) is far under the cap.
	if meta := parseHeadMeta(`<meta charset="utf-8" property="og:title" content="Fine">`); meta["og:title"] != "Fine" {
		t.Fatalf("normal tag broken by the caps: %+v", meta)
	}
}

func TestExtractMeta(t *testing.T) {
	cases := []struct {
		name                           string
		doc                            string
		wantTitle, wantDesc, wantImage string
		wantSite                       string
	}{
		{
			name: "opengraph tags",
			doc: `<html><head>
				<meta property="og:title" content="Cool Page">
				<meta property="og:description" content="A very cool page.">
				<meta property="og:image" content="https://ex.com/img.png">
				<meta property="og:site_name" content="Example">
				<title>fallback title</title>
			</head><body>ignored</body></html>`,
			wantTitle: "Cool Page", wantDesc: "A very cool page.",
			wantImage: "https://ex.com/img.png", wantSite: "Example",
		},
		{
			name:      "title element fallback",
			doc:       `<head><title>Just a Title</title></head>`,
			wantTitle: "Just a Title",
		},
		{
			name: "twitter card when no opengraph",
			doc: `<head>
				<meta name="twitter:title" content="Tweet Title">
				<meta name="twitter:description" content="tw desc">
				<meta name="twitter:image" content="https://ex.com/t.jpg">
			</head>`,
			wantTitle: "Tweet Title", wantDesc: "tw desc", wantImage: "https://ex.com/t.jpg",
		},
		{
			name: "attribute order and single quotes",
			doc: `<head><meta content='Ordered' property='og:title'>
				<meta name=description content=bare-desc></head>`,
			wantTitle: "Ordered", wantDesc: "bare-desc",
		},
		{
			name:      "html entities are unescaped",
			doc:       `<head><meta property="og:title" content="Tom &amp; Jerry &lt;3"></head>`,
			wantTitle: "Tom & Jerry <3",
		},
		{
			name:      "relative image resolved against page url",
			doc:       `<head><meta property="og:image" content="/assets/pic.png"></head>`,
			wantImage: "https://site.example/assets/pic.png",
		},
		{
			name:      "whitespace collapsed in title",
			doc:       "<head><title>  spread   over\n  lines  </title></head>",
			wantTitle: "spread over lines",
		},
		{
			name:      "body content is ignored",
			doc:       `<head><title>Head</title></head><body><meta property="og:title" content="Body"><h1>x</h1></body>`,
			wantTitle: "Head",
		},
		{
			name: "opengraph wins over twitter and title",
			doc: `<head>
				<title>plain</title>
				<meta name="twitter:title" content="tw">
				<meta property="og:title" content="og">
			</head>`,
			wantTitle: "og",
		},
		{
			name:      "no metadata yields empties",
			doc:       `<head></head><body>nothing</body>`,
			wantTitle: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pv := PreviewData{URL: "https://site.example/page"}
			extractMeta(tc.doc, "https://site.example/page", &pv)
			if pv.Title != tc.wantTitle {
				t.Errorf("title = %q, want %q", pv.Title, tc.wantTitle)
			}
			if pv.Description != tc.wantDesc {
				t.Errorf("desc = %q, want %q", pv.Description, tc.wantDesc)
			}
			if pv.Image != tc.wantImage {
				t.Errorf("image = %q, want %q", pv.Image, tc.wantImage)
			}
			if pv.SiteName != tc.wantSite {
				t.Errorf("site = %q, want %q", pv.SiteName, tc.wantSite)
			}
		})
	}
}

// titleElement must cap the raw <title> text before unescaping: a hostile
// ~1 MiB title of tiny whitespace-separated fields used to cost ~16 MiB of
// transient allocations in UnescapeString + clip's strings.Fields.
func TestTitleElementCapped(t *testing.T) {
	huge := strings.Repeat("a ", 500_000) // ~1 MiB of half-space fields
	got := titleElement("<title>" + huge + "</title>")
	if len(got) > maxTitleElBytes {
		t.Fatalf("title not capped: %d bytes", len(got))
	}
	// The normal path is unaffected: entities still unescape.
	if got := titleElement("<title>Tom &amp; Jerry</title>"); got != "Tom & Jerry" {
		t.Fatalf("normal title broken by the cap: %q", got)
	}
}

func TestClip(t *testing.T) {
	if got := clip("short", 100); got != "short" {
		t.Errorf("got %q", got)
	}
	if got := clip("abcdefghij", 5); got != "abcde…" {
		t.Errorf("got %q", got)
	}
	if got := clip("a\n\t b   c", 100); got != "a b c" {
		t.Errorf("whitespace not collapsed: %q", got)
	}
}

func TestResolveURL(t *testing.T) {
	cases := []struct{ page, ref, want string }{
		{"https://x.com/a/b", "/img.png", "https://x.com/img.png"},
		{"https://x.com/a/b", "pic.jpg", "https://x.com/a/pic.jpg"},
		{"https://x.com/", "https://cdn.x.com/i.png", "https://cdn.x.com/i.png"},
		{"https://x.com/", "//cdn.x.com/i.png", "https://cdn.x.com/i.png"},
		{"https://x.com/", "javascript:alert(1)", ""}, // non-http rejected
		{"https://x.com/", "ftp://x.com/i", ""},
	}
	for _, tc := range cases {
		if got := resolveURL(tc.page, tc.ref); got != tc.want {
			t.Errorf("resolveURL(%q, %q) = %q, want %q", tc.page, tc.ref, got, tc.want)
		}
	}
}

func TestIsImageType(t *testing.T) {
	yes := []string{"image/png", "image/jpeg", "IMAGE/JPEG", "image/gif; charset=binary", "image/webp"}
	no := []string{"text/html", "application/json", "", "image/svg+xml"}
	for _, ct := range yes {
		if !isImageType(ct) {
			t.Errorf("isImageType(%q) = false", ct)
		}
	}
	for _, ct := range no {
		if isImageType(ct) {
			t.Errorf("isImageType(%q) = true", ct)
		}
	}
}

// What extractMeta returns is cached. None of it may be a piece of the
// fetched document: every field is its own copy, whatever its length.
func TestExtractMetaCopiesOutOfTheDocument(t *testing.T) {
	inside := func(doc, s string) bool {
		if s == "" {
			return false
		}
		start := uintptr(unsafe.Pointer(unsafe.StringData(doc)))
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		return p >= start && p < start+uintptr(len(doc))
	}
	pad := "<!-- " + strings.Repeat("x", 64<<10) + " -->"
	for _, doc := range []string{
		`<html><head><meta property="og:title" content="Title"><meta property="og:description" content="Description">` +
			`<meta property="og:site_name" content="ExampleSite"><meta property="og:image" content="https://example.org/i.png">` + pad + `</head></html>`,
		`<html><head><title>Word</title><meta name="description" content="single">` + pad + `</head></html>`,
		`<html><head><title>Several words here</title><meta name="description" content="a &amp; b">` +
			`<meta property="og:image" content="/relative.png">` + pad + `</head></html>`,
	} {
		var pv PreviewData
		extractMeta(doc, "https://example.org/page", &pv)
		if pv.Title == "" || pv.Description == "" {
			t.Fatalf("nothing extracted: %+v", pv)
		}
		for name, v := range map[string]string{"title": pv.Title, "description": pv.Description, "site name": pv.SiteName, "image": pv.Image} {
			if inside(doc, v) {
				t.Errorf("the %s %q points into the document", name, v)
			}
		}
	}
}
