package main

import (
	"bytes"
	"context"
	"html"
	"image"
	"image/jpeg"
	_ "image/png" // register the PNG decoder for image.Decode
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

// Link previews for outgoing text.
//
// WhatsApp never builds a link preview on the receiving phone: the sender's
// client fetches the page and attaches title, description and a small JPEG to
// the message. The bridge used to send plain text (msg.Conversation), so every
// link arrived as a bare blue URL. These helpers build that preview.

const (
	maxPreviewHTML  = 1 << 20 // 1 MiB of page is plenty for <head>
	maxPreviewImage = 2 << 20 // 2 MiB
	thumbnailSide   = 300     // px, longer side of the inline JPEG
)

// ogData is what a page says about itself.
type ogData struct {
	Title       string
	Description string
	Image       string
}

var (
	urlRe   = regexp.MustCompile(`(?i)https?://[^\s<>"']+`)
	metaRe  = regexp.MustCompile(`(?is)<meta\s[^>]*>`)
	attrRe  = regexp.MustCompile(`(?is)([a-z:-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	titleRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
)

// linkPreviewEnabled reports whether outgoing text gets a link preview.
// On by default; WHATSAPP_LINK_PREVIEW=0 or =false turns it off.
func linkPreviewEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("WHATSAPP_LINK_PREVIEW")))
	return v != "0" && v != "false"
}

// firstURL returns the first http:// or https:// URL in text, with trailing
// punctuation ) . , ! ? ; : and quotes stripped, or "" when there is none.
func firstURL(text string) string {
	return strings.TrimRight(urlRe.FindString(text), `).,!?;:'"`)
}

// parseOpenGraph reads og:title, og:description and og:image from <meta> tags
// (property= or name=, attributes in any order, case-insensitive). Title falls
// back to <title>, description to <meta name="description">. The image URL is
// resolved against pageURL. HTML entities are unescaped and whitespace trimmed.
func parseOpenGraph(page []byte, pageURL string) ogData {
	meta := map[string]string{}
	for _, tag := range metaRe.FindAll(page, -1) {
		attrs := map[string]string{}
		for _, m := range attrRe.FindAllSubmatch(tag, -1) {
			attrs[strings.ToLower(string(m[1]))] = string(m[2]) + string(m[3])
		}
		key := strings.ToLower(attrs["property"])
		if key == "" {
			key = strings.ToLower(attrs["name"])
		}
		if _, seen := meta[key]; key != "" && !seen {
			meta[key] = clean(attrs["content"])
		}
	}
	og := ogData{Title: meta["og:title"], Description: meta["og:description"], Image: meta["og:image"]}
	if og.Title == "" {
		if m := titleRe.FindSubmatch(page); m != nil {
			og.Title = clean(string(m[1]))
		}
	}
	if og.Description == "" {
		og.Description = meta["description"]
	}
	if og.Image != "" {
		if base, err := url.Parse(pageURL); err == nil {
			if ref, err := url.Parse(og.Image); err == nil {
				og.Image = base.ResolveReference(ref).String()
			}
		}
	}
	return og
}

func clean(s string) string { return strings.TrimSpace(html.UnescapeString(s)) }

// makeThumbnail decodes a JPEG or PNG and returns a JPEG whose longer side is
// at most maxSide pixels (never upscaled). Undecodable input is an error.
func makeThumbnail(img []byte, maxSide int) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(img))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if long := max(w, h); long > maxSide {
		w, h = max(1, w*maxSide/long), max(1, h*maxSide/long)
	}
	// ponytail: nearest-neighbour scaling, good enough for a 300 px chat thumbnail;
	// golang.org/x/image/draw if previews ever look jagged.
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dst.Set(x, y, src.At(b.Min.X+x*b.Dx()/w, b.Min.Y+y*b.Dy()/h))
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 70}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// fetch GETs u and returns at most limit bytes of a 2xx body.
func fetch(ctx context.Context, hc *http.Client, u string, limit int64) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; whatsapp-mcp link preview)")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return body, err == nil
}

// buildLinkPreview returns an ExtendedTextMessage for text: Text = text,
// MatchedText = the first URL, Title and Description from the page, and
// JPEGThumbnail when the og:image downloads and decodes. It returns nil (the
// caller then sends plain text) when text has no URL, the page request fails or
// is not 2xx, or the page has no title. It reads at most 1 MiB of HTML and
// 2 MiB of image; the caller sets the client timeout.
func buildLinkPreview(ctx context.Context, hc *http.Client, text string) *waProto.ExtendedTextMessage {
	u := firstURL(text)
	if u == "" {
		return nil
	}
	page, ok := fetch(ctx, hc, u, maxPreviewHTML)
	if !ok {
		return nil
	}
	og := parseOpenGraph(page, u)
	if og.Title == "" {
		return nil
	}
	ext := &waProto.ExtendedTextMessage{
		Text:        proto.String(text),
		MatchedText: proto.String(u),
		Title:       proto.String(og.Title),
		Description: proto.String(og.Description),
	}
	if firstURL(og.Image) != "" {
		if img, ok := fetch(ctx, hc, og.Image, maxPreviewImage); ok {
			if thumb, err := makeThumbnail(img, thumbnailSide); err == nil {
				ext.JPEGThumbnail = thumb
			}
		}
	}
	return ext
}

// textWithPreview is the send path's hook: a preview for message, or nil for
// plain text (preview off, no link, or the page could not be read in time).
func textWithPreview(message string) *waProto.ExtendedTextMessage {
	if !linkPreviewEnabled() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return buildLinkPreview(ctx, &http.Client{Timeout: 8 * time.Second}, message)
}
