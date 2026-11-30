package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/yetone/magpie/internal/provider"
)

// wireImage is one inline image of a request: where its JSON string sits,
// the data URL it is, and its detail. It is responseImages' unit.
type wireImage struct {
	at, end int
	url     string
	detail  string
}

// responseImages are the input_image data URLs of a Responses body, oldest
// first, where each sits. It reads the body once; the paths of an image
// are never looked up from the top again (see codexImagesFit).
func responseImages(body []byte) []wireImage {
	var out []wireImage
	getIn(body, "input").ForEach(func(_, item gjson.Result) bool {
		if !strings.Contains(item.Raw, "input_image") {
			return true
		}
		item.ForEach(func(key, parts gjson.Result) bool {
			if key.Str != "content" && key.Str != "output" || !parts.IsArray() {
				return true
			}
			parts.ForEach(func(_, part gjson.Result) bool {
				var kind, detail, url gjson.Result
				part.ForEach(func(k, v gjson.Result) bool {
					switch {
					case k.Str == "type" && !kind.Exists():
						kind = v
					case k.Str == "detail" && !detail.Exists():
						detail = v
					case k.Str == "image_url" && !url.Exists():
						url = v
					}
					return true
				})
				if kind.String() != "input_image" {
					return true
				}
				end := url.Index + len(url.Raw)
				if url.Type != gjson.String || url.Index <= 0 || end > len(body) || string(body[url.Index:end]) != url.Raw || !strings.HasPrefix(url.Str, "data:") {
					return true
				}
				out = append(out, wireImage{at: url.Index, end: end, url: url.Str, detail: detail.String()})
				return true
			})
			return true
		})
		return true
	})
	return out
}

// imagesAnywhere are every inline image of a protocol's conversation,
// oldest first, the latest user message's included: a compaction's summary
// needs no pixels, so even those may go when the request weighs too much.
func imagesAnywhere(to provider.Protocol, body []byte) []capImage {
	var items []gjson.Result
	getIn(body, historyOf(to)).ForEach(func(_, it gjson.Result) bool {
		items = append(items, it)
		return true
	})
	var out []capImage
	var walk func(v gjson.Result, depth int)
	walk = func(v gjson.Result, depth int) {
		if depth > 6 || !v.IsObject() && !v.IsArray() {
			return
		}
		if v.IsObject() {
			if with := imageWith(to, v); with != "" {
				end := v.Index + len(v.Raw)
				if len(v.Raw) >= 1<<10 && v.Index > 0 && end <= len(body) && string(body[v.Index:end]) == v.Raw {
					out = append(out, capImage{at: v.Index, end: end, with: with})
				}
				return
			}
		}
		v.ForEach(func(_, c gjson.Result) bool {
			walk(c, depth+1)
			return true
		})
	}
	for _, it := range items {
		walk(it, 0)
	}
	return out
}

// spliceImages replaces the images at their places with with's text.
func spliceImages(body []byte, ims []capImage) []byte {
	var b bytes.Buffer
	b.Grow(len(body))
	last := 0
	for _, im := range ims {
		if im.at < last {
			continue
		}
		b.Write(body[last:im.at])
		b.WriteString(im.with)
		last = im.end
	}
	b.Write(body[last:])
	return b.Bytes()
}

// dropImagesToWire is body with its oldest images left out until the wire
// estimate is under target, and how many went: the latest user message's
// too when all (a compacting agent's summary). ok is false when no image
// could go or the body has none.
func dropImagesToWire(to provider.Protocol, base string, body []byte, target int, all bool) ([]byte, int, bool) {
	wire := wireBytes(to, base, body)
	if wire <= target {
		return body, 0, false
	}
	ims := historyImages(to, body)
	if all {
		ims = imagesAnywhere(to, body)
	}
	if len(ims) == 0 {
		return body, 0, false
	}
	// a dropped image saves about the image's own bytes on the wire:
	// base64 of it deflates back to them
	need, n := wire-target, 0
	for n < len(ims) && need > 0 {
		need -= (ims[n].end - ims[n].at) / 4 * 3
		n++
	}
	if n == 0 {
		return body, 0, false
	}
	return spliceImages(body, ims[:n]), n, true
}

// shrinkToWire is body whose inline images were made smaller until the wire
// estimate is under target, and how many were made again. Only a Responses
// body's input_image data URLs are made again; another protocol's images
// are left to dropImagesToWire.
func shrinkToWire(to provider.Protocol, base string, body []byte, target int) ([]byte, int) {
	if to != provider.Responses {
		return body, 0
	}
	parts := responseImages(body)
	if len(parts) == 0 {
		return body, 0
	}
	made := 0
	for round := 0; round < 3; round++ {
		wire := wireBytes(to, base, body)
		if wire <= target {
			break
		}
		excess, total := wire-target, 0
		for _, p := range parts {
			total += len(p.url)
		}
		if total <= 0 || excess <= 0 {
			break
		}
		var out bytes.Buffer
		last, changed := 0, false
		for _, p := range parts {
			raw := len(p.url) / 4 * 3
			allow := raw - excess*raw/total
			allow = max(allow, 32<<10)
			if allow >= raw {
				continue
			}
			comma := strings.IndexByte(p.url, ',')
			if comma < 0 || !strings.HasSuffix(p.url[:comma], ";base64") {
				continue
			}
			e := refitUnder(p.url[comma+1:], allow)
			if e.data == nil || len(e.data) >= raw {
				continue
			}
			out.Write(body[last:p.at])
			out.WriteByte('"')
			out.WriteString(e.url())
			out.WriteByte('"')
			last = p.end
			changed = true
			made++
		}
		if !changed {
			break
		}
		out.Write(body[last:])
		body = out.Bytes()
		parts = responseImages(body)
	}
	return body, made
}

// budgetKey names an image's data URL made again to at most bucket bytes.
func budgetKey(b64 string, bucket int) [32]byte {
	h := sha256.New()
	var n [8]byte
	for i := range n {
		n[i] = byte(bucket >> (8 * i))
	}
	h.Write(n[:])
	h.Write([]byte(b64))
	var k [32]byte
	h.Sum(k[:0])
	return k
}

// refitUnder is an image's base64 made small enough to weigh at most
// allowance bytes, kept the way fitted keeps what it made. An image it
// can't make smaller comes back as it was (no data). The allowance is
// rounded down to 64 KB, so an entry kept for one fits every one above it.
func refitUnder(b64 string, allowance int) fitEntry {
	bucket := allowance / 65536 * 65536
	bucket = max(bucket, 16<<10)
	k := budgetKey(b64, bucket)
	if e, ok := fitted.get(k); ok {
		return e
	}
	e := refitUnderOnce(b64, bucket)
	if e.data != nil {
		fitted.put(k, e)
	}
	return e
}

// refitUnderOnce decodes an image and writes it again, shrinking it as
// little as it can for allowance: a JPEG by quality first and then size, a
// PNG by size alone (text stays crisp), a GIF as a PNG. The smallest it
// made is what comes back when none fit.
func refitUnderOnce(b64 string, allowance int) fitEntry {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) > codexImageMaxBytes {
		return fitEntry{}
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return fitEntry{}
	}
	var src image.Image
	switch format {
	case "png":
		src, err = png.Decode(bytes.NewReader(raw))
	case "jpeg":
		src, err = jpeg.Decode(bytes.NewReader(raw))
	case "gif":
		src, err = gif.Decode(bytes.NewReader(raw))
	default:
		return fitEntry{}
	}
	if err != nil {
		return fitEntry{}
	}
	refits.Add(1)
	var best fitEntry
	keep := func(mime string, b []byte) bool {
		if best.data == nil || len(b) < len(best.data) {
			best = fitEntry{mime: mime, data: bytes.Clone(b)}
		}
		return len(b) <= allowance
	}
	for _, scale := range []float64{1, .85, .7, .55, .45, .35} {
		w, h := int(float64(cfg.Width)*scale), int(float64(cfg.Height)*scale)
		if scale < 1 && (w < 320 || h < 320) {
			break
		}
		img := src
		if w != cfg.Width || h != cfg.Height {
			img = triangleResize(src, w, h)
		}
		if format == "jpeg" {
			for _, q := range []int{85, 75, 65, 55, 45} {
				var b bytes.Buffer
				if jpeg.Encode(&b, img, &jpeg.Options{Quality: q}) != nil {
					continue
				}
				if keep("image/jpeg", b.Bytes()) {
					return best
				}
			}
			continue
		}
		var b bytes.Buffer
		if png.Encode(&b, img) != nil {
			continue
		}
		if keep("image/png", b.Bytes()) {
			return best
		}
	}
	return best
}
