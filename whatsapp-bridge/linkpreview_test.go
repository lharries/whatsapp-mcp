package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			im.Set(x, y, color.RGBA{uint8(x), uint8(y), 128, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, im); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	var b bytes.Buffer
	if err := jpeg.Encode(&b, im, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestLinkPreviewEnabled(t *testing.T) {
	// unset must mean on, or every deployment silently loses previews.
	t.Run("unset", func(t *testing.T) {
		t.Setenv("WHATSAPP_LINK_PREVIEW", "")
		if !linkPreviewEnabled() {
			t.Fatal("want true")
		}
	})
	for v, want := range map[string]bool{"0": false, "false": false, "1": true} {
		t.Run(v, func(t *testing.T) {
			t.Setenv("WHATSAPP_LINK_PREVIEW", v)
			if got := linkPreviewEnabled(); got != want {
				t.Fatalf("got %v want %v", got, want)
			}
		})
	}
}

func TestFirstURL(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain text has no url", "hello world", ""},
		{"trailing period stripped", "see https://a.com/x.", "https://a.com/x"},
		{"wrapping parens stripped", "(https://a.com/y)", "https://a.com/y"},
		{"first of two wins", "https://a.com/1 and https://b.com/2", "https://a.com/1"},
		{"ftp ignored", "ftp://x.com/file", ""},
		{"http accepted", "go http://a.com/z now", "http://a.com/z"},
		{"newline ends url", "https://a.com/n\nnext line", "https://a.com/n"},
		{"trailing comma/exclaim/quote stripped", `"https://a.com/q",`, "https://a.com/q"},
		{"query string kept", "https://a.com/p?a=1&b=2", "https://a.com/p?a=1&b=2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := firstURL(c.in); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

func TestParseOpenGraph(t *testing.T) {
	cases := []struct {
		name, html, page string
		want             ogData
	}{
		{"property tags", `<meta property="og:title" content="T"><meta property="og:description" content="D"><meta property="og:image" content="https://x.com/i.png">`,
			"https://x.com/", ogData{"T", "D", "https://x.com/i.png"}},
		{"name= variant", `<meta name="og:title" content="T2">`, "https://x.com/", ogData{Title: "T2"}},
		{"content before property", `<meta content="T3" property="og:title">`, "https://x.com/", ogData{Title: "T3"}},
		{"uppercase tags and attrs", `<META PROPERTY="og:title" CONTENT="T4">`, "https://x.com/", ogData{Title: "T4"}},
		{"fallback to title and meta description", `<html><head><title>Plain</title><meta name="description" content="Desc"></head>`,
			"https://x.com/", ogData{Title: "Plain", Description: "Desc"}},
		{"og wins over title tag", `<title>Old</title><meta property="og:title" content="New">`, "https://x.com/", ogData{Title: "New"}},
		{"relative image resolved", `<meta property="og:image" content="/img/a.png">`, "https://site.com/post/1",
			ogData{Image: "https://site.com/img/a.png"}},
		{"entities unescaped", `<meta property="og:title" content="Tom &amp; Jerry&#39;s">`, "https://x.com/", ogData{Title: "Tom & Jerry's"}},
		{"whitespace trimmed", "<meta property=\"og:title\" content=\"  spaced \n\">", "https://x.com/", ogData{Title: "spaced"}},
		{"empty page", ``, "https://x.com/", ogData{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseOpenGraph([]byte(c.html), c.page); got != c.want {
				t.Fatalf("got %+v want %+v", got, c.want)
			}
		})
	}
}

func decodeJPEGSize(t *testing.T, b []byte) (int, int) {
	t.Helper()
	im, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("not a jpeg: %v", err)
	}
	return im.Bounds().Dx(), im.Bounds().Dy()
}

func TestMakeThumbnail(t *testing.T) {
	// downscale keeps aspect ratio and outputs JPEG.
	t.Run("downscale png", func(t *testing.T) {
		out, err := makeThumbnail(pngBytes(t, 1200, 600), 300)
		if err != nil {
			t.Fatal(err)
		}
		if w, h := decodeJPEGSize(t, out); w != 300 || h != 150 {
			t.Fatalf("got %dx%d", w, h)
		}
	})
	// small images must not be blown up.
	t.Run("no upscale", func(t *testing.T) {
		out, err := makeThumbnail(pngBytes(t, 100, 50), 300)
		if err != nil {
			t.Fatal(err)
		}
		if w, h := decodeJPEGSize(t, out); w != 100 || h != 50 {
			t.Fatalf("got %dx%d", w, h)
		}
	})
	// og:image is often already a JPEG.
	t.Run("jpeg input", func(t *testing.T) {
		out, err := makeThumbnail(jpegBytes(t, 600, 300), 300)
		if err != nil {
			t.Fatal(err)
		}
		if w, h := decodeJPEGSize(t, out); w != 300 || h != 150 {
			t.Fatalf("got %dx%d", w, h)
		}
	})
	// garbage must be an error, not a panic or empty success.
	t.Run("garbage", func(t *testing.T) {
		if _, err := makeThumbnail([]byte("not an image"), 300); err == nil {
			t.Fatal("want error")
		}
	})
}

func previewServer(t *testing.T, page func(base string) string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/img.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(pngBytes(t, 800, 400))
		case "/notimg.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("definitely not a png"))
		case "/missing.png", "/gone":
			http.NotFound(w, r)
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, page(srv.URL))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBuildLinkPreview(t *testing.T) {
	hc := &http.Client{Timeout: 10 * time.Second}
	ctx := context.Background()
	og := func(img string) func(string) string {
		return func(base string) string {
			s := `<html><head><meta property="og:title" content="Hello"><meta property="og:description" content="World">`
			if img != "" {
				s += `<meta property="og:image" content="` + base + img + `">`
			}
			return s + `</head></html>`
		}
	}

	// happy path: all fields wired to the right proto fields.
	t.Run("full preview", func(t *testing.T) {
		srv := previewServer(t, og("/img.png"))
		text := "look " + srv.URL + "/page now"
		m := buildLinkPreview(ctx, hc, text)
		if m == nil {
			t.Fatal("nil preview")
		}
		if m.GetText() != text {
			t.Errorf("Text %q", m.GetText())
		}
		if m.GetMatchedText() != srv.URL+"/page" {
			t.Errorf("MatchedText %q", m.GetMatchedText())
		}
		if m.GetTitle() != "Hello" || m.GetDescription() != "World" {
			t.Errorf("title/desc %q %q", m.GetTitle(), m.GetDescription())
		}
		if len(m.GetJPEGThumbnail()) == 0 {
			t.Fatal("no thumbnail")
		}
		decodeJPEGSize(t, m.GetJPEGThumbnail())
	})

	// no URL means plain text path.
	t.Run("no url", func(t *testing.T) {
		if m := buildLinkPreview(ctx, hc, "just words"); m != nil {
			t.Fatal("want nil")
		}
	})

	// 404 page must not produce a preview of the error page.
	t.Run("page 404", func(t *testing.T) {
		srv := previewServer(t, og(""))
		if m := buildLinkPreview(ctx, hc, srv.URL+"/gone"); m != nil {
			t.Fatal("want nil")
		}
	})

	// no title at all: nothing worth previewing.
	t.Run("no title", func(t *testing.T) {
		srv := previewServer(t, func(string) string { return "<html><body>hi</body></html>" })
		if m := buildLinkPreview(ctx, hc, srv.URL+"/p"); m != nil {
			t.Fatal("want nil")
		}
	})

	// broken image degrades to a preview without thumbnail, not to nothing.
	t.Run("image 404", func(t *testing.T) {
		srv := previewServer(t, og("/missing.png"))
		m := buildLinkPreview(ctx, hc, srv.URL+"/p")
		if m == nil || m.GetTitle() != "Hello" || len(m.GetJPEGThumbnail()) != 0 {
			t.Fatalf("got %+v", m)
		}
	})

	// image bytes that do not decode must not leak into the thumbnail.
	t.Run("image not an image", func(t *testing.T) {
		srv := previewServer(t, og("/notimg.png"))
		m := buildLinkPreview(ctx, hc, srv.URL+"/p")
		if m == nil || m.GetTitle() != "Hello" || len(m.GetJPEGThumbnail()) != 0 {
			t.Fatalf("got %+v", m)
		}
	})

	// 1 MiB read cap: tags after the cap are invisible, and the call returns.
	t.Run("html over 1MiB cap", func(t *testing.T) {
		srv := previewServer(t, func(string) string {
			return "<html><head>" + strings.Repeat("x", 1<<20+4096) +
				`<meta property="og:title" content="Late"></head></html>`
		})
		res := make(chan interface{ GetTitle() string }, 1)
		go func() {
			if m := buildLinkPreview(ctx, hc, srv.URL+"/big"); m != nil {
				res <- m
			} else {
				res <- nil
			}
		}()
		select {
		case m := <-res:
			if m != nil {
				t.Fatalf("want nil, got title %q", m.GetTitle())
			}
		case <-time.After(15 * time.Second):
			t.Fatal("hung")
		}
	})
}
