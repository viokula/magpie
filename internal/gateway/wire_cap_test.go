package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/proxycap"
	"github.com/yetone/magpie/internal/settings"
)

// saveSettings saves s and puts what was there back when the test ends.
func saveSettings(t *testing.T, s settings.Settings) {
	t.Helper()
	was := settings.Load()
	if err := settings.Save(s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { settings.Save(was) })
}

// noiseURL is a w by w image no compressor makes small, as a data URL's
// base64, so a request with it weighs what its pixels say.
func noiseURL(w int) string { return base64.StdEncoding.EncodeToString(noisePNG(w, w, 1)) }

func responsesBody(images ...string) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"gpt-6.2-sol","stream":true,"input":[`)
	for i, img := range images {
		fmt.Fprintf(&b, `{"type":"message","role":"user","content":[{"type":"input_text","text":"look at screen %d"},{"type":"input_image","image_url":"data:image/png;base64,%s"}]},`, i, img)
	}
	b.WriteString(`{"type":"message","role":"user","content":[{"type":"input_text","text":"the latest ask"}]}]}`)
	return []byte(b.String())
}

func TestWireBytesIsPlainForOtherProtocols(t *testing.T) {
	body := []byte(strings.Repeat("a", 1000))
	if got := wireBytes(provider.Chat, "https://open.bigmodel.cn/api/paas/v4", body); got != len(body) {
		t.Fatalf("wireBytes = %d, want %d", got, len(body))
	}
}

func TestWireCapLeavesDirectRequestsAlone(t *testing.T) {
	saveSettings(t, settings.Settings{Proxy: "direct"})
	restore := proxycap.UseForTests(map[string]int{"px|chatgpt.com": 1000})
	defer restore()
	s := &Server{}
	p := provider.Provider{ID: "codex", Responses: provider.CodexBase}
	body := responsesBody(noiseURL(300))
	out, refusal := s.fitWireCap(context.Background(), p, provider.Responses, "/responses", body)
	if refusal != nil {
		t.Fatalf("refused a direct request: status %d", refusal.StatusCode)
	}
	if !bytes.Equal(out, body) {
		t.Fatal("a direct request was fitted")
	}
}

func TestWireCapFitsImagesBeforeSending(t *testing.T) {
	const cap = 300_000
	saveSettings(t, settings.Settings{Proxy: "http://127.0.0.1:9"})
	restore := proxycap.UseForTests(map[string]int{"127.0.0.1:9|chatgpt.com": cap})
	defer restore()
	s := &Server{}
	p := provider.Provider{ID: "codex", Responses: provider.CodexBase}
	body := responsesBody(noiseURL(400))
	if len(body) <= wireRoom(cap) {
		t.Fatalf("the test body is only %d bytes, under the target", len(body))
	}
	out, refusal := s.fitWireCap(context.Background(), p, provider.Responses, "/responses", body)
	if refusal != nil {
		t.Fatalf("refused instead of fitting: %d", refusal.StatusCode)
	}
	if wireBytes(provider.Responses, provider.CodexBase+"/responses", out) > wireRoom(cap) {
		t.Fatalf("fitted body is %d bytes on the wire, over %d", wireBytes(provider.Responses, provider.CodexBase+"/responses", out), wireRoom(cap))
	}
	if !strings.Contains(string(out), "the latest ask") {
		t.Fatal("the text was changed")
	}
	for _, img := range responseImages(out) {
		comma := strings.IndexByte(img.url, ',')
		raw, err := base64.StdEncoding.DecodeString(img.url[comma+1:])
		if err != nil {
			t.Fatalf("a fitted image no longer decodes: %v", err)
		}
		if _, err := png.Decode(bytes.NewReader(raw)); err != nil {
			t.Fatalf("a fitted image is not a PNG: %v", err)
		}
	}
}

func TestWireCapRefusesWhatCannotFit(t *testing.T) {
	saveSettings(t, settings.Settings{Proxy: "http://127.0.0.1:9"})
	restore := proxycap.UseForTests(map[string]int{"127.0.0.1:9|chatgpt.com": 10_000})
	defer restore()
	s := &Server{}
	p := provider.Provider{ID: "codex", Responses: provider.CodexBase}
	body := []byte(`{"model":"gpt-6.2-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("t", 50_000) + `"}]}]}`)
	if _, refusal := s.fitWireCap(context.Background(), p, provider.Responses, "/responses", body); refusal == nil {
		t.Fatal("a request that can't fit was sent")
	}
}

func TestOverWireCapSaysItInTheClientShape(t *testing.T) {
	s := &Server{}
	p := provider.Provider{ID: "codex", Name: "ChatGPT"}
	key := "proxysg.huawei.com:8080|chatgpt.com"

	res := s.overWireCap(p, provider.Responses, provider.Responses, key, 1_300_000, 1_000_000)
	var said struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	b, _ := io.ReadAll(res.Body)
	if json.Unmarshal(b, &said) != nil || res.StatusCode != 413 || said.Error.Type != "request_too_large" {
		t.Fatalf("Responses refusal: %d %s", res.StatusCode, b)
	}
	if !strings.Contains(said.Error.Message, "proxysg.huawei.com:8080") || !strings.Contains(said.Error.Message, "chatgpt.com") {
		t.Fatalf("the refusal names no proxy or host: %s", said.Error.Message)
	}

	res = s.overWireCap(p, provider.Responses, provider.Anthropic, key, 1_300_000, 1_000_000)
	b, _ = io.ReadAll(res.Body)
	if json.Unmarshal(b, &said) != nil || res.StatusCode != 400 || said.Type != "error" || said.Error.Type != "invalid_request_error" {
		t.Fatalf("Anthropic refusal: %d %s", res.StatusCode, b)
	}
	if !strings.HasPrefix(said.Error.Message, "prompt is too long:") {
		t.Fatalf("Anthropic refusal doesn't say prompt is too long: %s", said.Error.Message)
	}
}

func TestDropImagesToWireKeepsTheLatest(t *testing.T) {
	s := &Server{}
	_ = s
	body := responsesBody(noiseURL(120), noiseURL(121), noiseURL(122))
	oldest := responseImages(body)[0].url
	out, n, ok := dropImagesToWire(provider.Responses, provider.CodexBase+"/responses", body, len(body)/2, false)
	if !ok || n == 0 {
		t.Fatal("no image was left out")
	}
	if strings.Contains(string(out), oldest) {
		t.Fatal("the oldest image was kept")
	}
	if !strings.Contains(string(out), "the latest ask") {
		t.Fatal("the latest text went")
	}
	out, n, ok = dropImagesToWire(provider.Responses, provider.CodexBase+"/responses", body, 1000, true)
	if !ok || n != 3 || strings.Contains(string(out), "input_image") {
		t.Fatalf("a compaction keeps no image: %d, %d left", n, len(responseImages(out)))
	}
}

func TestProxyCapsKeepTheSmaller(t *testing.T) {
	restore := proxycap.UseForTests(nil)
	defer restore()
	key := "px:8080|chatgpt.com"
	if proxycap.Learn(key, 750_000) != 750_000 || proxycap.Of(key) != 750_000 {
		t.Fatal("the learned cap is not read")
	}
	proxycap.Learn(key, 900_000)
	if proxycap.Of(key) != 750_000 {
		t.Fatal("a larger refusal raised the cap")
	}
	if proxycap.HostCap("chatgpt.com") != 750_000 || proxycap.HostCap("api.example.com") != 0 {
		t.Fatal("HostCap reads another host's cap")
	}
}
