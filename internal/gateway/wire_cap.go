package gateway

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/yetone/magpie/internal/netproxy"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/proxycap"
)

// A proxy's cap on the bytes of one request, as a page of its own says.
//
// Some corporate proxies turn away a request over a size of their own with
// an HTML page in place of the vendor's answer: HIS answers one of about
// 1 MB with "该网站上传文件受限" (2026-11-30, proxysg.huawei.com). The page
// names no number magpie can read, and the request went out whole: every
// turn with a screenshot past it failed, and Codex and Claude Code, told a
// web page, neither compacted nor stopped asking the same body.
//
// So a page that answers a request magpie sent through a proxy is read as
// the proxy refusing the request for its bytes: the cap is learned at
// three quarters of what that request weighed on the wire, by the proxy and
// the host ("proxy|host", as a proxy may hold one site to another size),
// and the request is fitted and asked again. Every request after it is
// fitted before it is sent (fitWireCap): its images are made smaller to a
// byte budget, the oldest left out, and one even that can't fit is refused
// here — 413 to OpenAI's shapes, Anthropic's prompt-too-long to Claude's,
// which makes the agent compact instead of being stopped by a page it
// can't read.
//
// The wire is what the transport compresses: a Codex turn goes zstd over
// HTTP and deflated over the WebSocket, so the larger of the two is what
// the cap is checked against. A body that isn't a Codex turn goes as it is.

type clientProtoKey struct{}

// withClientProto is ctx carrying the protocol the client speaks, for a
// refusal said in its shape rather than the vendor's (fitWireCap).
func withClientProto(ctx context.Context, from provider.Protocol) context.Context {
	return context.WithValue(ctx, clientProtoKey{}, from)
}

// clientProtoOf is the protocol the client speaks, "" when the request
// wasn't made by an agent's route.
func clientProtoOf(ctx context.Context) provider.Protocol {
	p, _ := ctx.Value(clientProtoKey{}).(provider.Protocol)
	return p
}

// wireRoom is what a request is fitted to under a cap: 95% of it, room for
// the headers and a frame's own bytes.
func wireRoom(n int) int { return n / 100 * 95 }

// capHost is what a proxy cap key's host is: the site the proxy was asked
// for, not the proxy.
func capHost(key string) string {
	if i := strings.IndexByte(key, '|'); i >= 0 {
		return key[i+1:]
	}
	return key
}

// proxyKey is the proxy and host a request to base+path goes through, as
// "proxy|host"; "" when it goes direct. It asks netproxy the way the
// transport does, so the provider's own proxy, the settings' and the
// system's are read as they are for the request itself.
func (s *Server) proxyKey(ctx context.Context, p provider.Provider, to provider.Protocol, path string) string {
	base := p.Base(to)
	if base == "" {
		return ""
	}
	u, err := url.Parse(base + path)
	if err != nil || u.Host == "" {
		return ""
	}
	req, err := http.NewRequestWithContext(p.Via(ctx), http.MethodPost, u.String(), nil)
	if err != nil {
		return ""
	}
	px, err := netproxy.Func(req)
	if err != nil || px == nil {
		return ""
	}
	return px.Host + "|" + strings.ToLower(u.Hostname())
}

// wireCap is the cap a request to key is fitted under: what a proxy
// refused for it, learned and kept in proxy-caps.json. 0 when none is
// known.
func (s *Server) wireCap(key string) int { return proxycap.Of(key) }

// wireBytes is what body weighs on the way out: a Codex turn goes
// zstd-compressed over HTTP and deflated over the WebSocket, so the larger
// of the two; every other body goes as it is. Bodies too big for either to
// come under a cap are their own size, which is over it.
func wireBytes(to provider.Protocol, base string, body []byte) int {
	const most = 64 << 20
	if to != provider.Responses || len(body) == 0 {
		return len(body)
	}
	u, err := url.Parse(base)
	if err != nil || !provider.CodexTurnURL(u) {
		return len(body)
	}
	if len(body) > most {
		return len(body)
	}
	return max(provider.CodexCompressedLen(body), flateLen(body))
}

// flateLen is body deflated as the WebSocket's own compression writes it:
// the socket's frames carry about this many bytes. The bytes are counted,
// not kept.
func flateLen(body []byte) int {
	var n byteCount
	w, err := flate.NewWriter(&n, flate.BestSpeed)
	if err != nil {
		return len(body)
	}
	if _, err := w.Write(body); err != nil {
		return len(body)
	}
	if err := w.Close(); err != nil {
		return len(body)
	}
	return int(n)
}

// byteCount counts what is written to it, keeping none of it.
type byteCount int

func (c *byteCount) Write(p []byte) (int, error) {
	*c += byteCount(len(p))
	return len(p), nil
}

// fitWireCap is body before it goes out: under the cap a proxy takes for
// it, or a refusal when it can't be. A request that goes direct, or one
// with no cap known, is returned as it is, byte for byte.
func (s *Server) fitWireCap(ctx context.Context, p provider.Provider, to provider.Protocol, path string, body []byte) ([]byte, *http.Response) {
	if countsTokens(path) {
		return body, nil // a count, not a send: nothing is fitted under a send's cap
	}
	key := s.proxyKey(ctx, p, to, path)
	if key == "" {
		return body, nil
	}
	n := s.wireCap(key)
	if n <= 0 {
		return body, nil
	}
	target := wireRoom(n)
	if target <= 0 || len(body) <= target {
		return body, nil
	}
	base := p.Base(to) + path
	was := wireBytes(to, base, body)
	if was <= target {
		return body, nil
	}
	client := clientProtoOf(ctx)
	if client == "" {
		client = to
	}
	out, shrunk := shrinkToWire(to, base, body, target)
	w, left := wireBytes(to, base, out), 0
	if w > target {
		if o, k, ok := dropImagesToWire(to, base, out, target, factsOf(to, out).compact); ok {
			out, left = o, k
			w = wireBytes(to, base, out)
		}
	}
	if w <= target {
		log.Printf("%s: a request of %s on the wire is over the %s a proxy takes for %s; fitted to %s in %s (%d images re-encoded, %d left out)", p.Name, mb(was), mb(n), capHost(key), mb(w), s.proxyOf(key), shrunk, left)
		return out, nil
	}
	return out, s.overWireCap(p, to, client, key, w, n)
}

// proxyOf is the proxy a cap key names, for a log line.
func (s *Server) proxyOf(key string) string {
	if i := strings.IndexByte(key, '|'); i >= 0 {
		return key[:i]
	}
	return key
}

// overWireCap is a request refused for the bytes a proxy takes, said in
// the client's own shape: OpenAI's 413, Anthropic's prompt-too-long (which
// is what makes Claude compact rather than stop), or Gemini's 400.
func (s *Server) overWireCap(p provider.Provider, to, client provider.Protocol, key string, size, n int) *http.Response {
	msg := fmt.Sprintf("the request is %s after compression, over the %s a proxy (%s) takes in one request to %s", mb(size), mb(n), s.proxyOf(key), capHost(key))
	msg += " — " + requestBytesHint
	status := http.StatusRequestEntityTooLarge
	var v any
	switch client {
	case provider.Anthropic:
		status = http.StatusBadRequest
		v = map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": "prompt is too long: " + msg}}
	case provider.Responses:
		v = map[string]any{"type": "error", "error": map[string]any{"type": "request_too_large", "message": msg}}
	case provider.Gemini:
		v = map[string]any{"error": map[string]any{"code": status, "message": msg, "status": "INVALID_ARGUMENT"}}
	default:
		v = map[string]any{"error": map[string]any{"type": "request_too_large", "message": msg}}
	}
	b, _ := json.Marshal(v)
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(b)),
		ContentLength: int64(len(b)),
	}
}

// refitProxyCap is a page a proxy answered a request magpie sent through
// it with: the cap learned by proxy and host, the request fitted and asked
// again as often as that lowers it, and a refusal said as its own when it
// can't. It answers nil when the response isn't one, so that the vendor's
// own refusals are read as they always were.
func (s *Server) refitProxyCap(ctx context.Context, p provider.Provider, to provider.Protocol, path string, body []byte, in http.Header, res *http.Response) (*http.Response, error) {
	key := s.proxyKey(ctx, p, to, path)
	if key == "" {
		return nil, nil
	}
	switch res.StatusCode {
	case http.StatusForbidden, http.StatusRequestEntityTooLarge,
		http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
		520, 521, 522, 523, 524:
	default:
		return nil, nil
	}
	// a page in place of the API's answer, and one whose status says it is
	// the proxy's: a vendor's JSON refusal is left to body_cap.go, and so
	// is a firewall's block page, which says nothing about the request's
	// size
	b := peekError(res)
	if provider.EdgeBlocked(b) {
		return nil, nil
	}
	if _, ok := provider.Unsaid(b); !ok {
		return nil, nil
	}
	base := p.Base(to) + path
	sent := wireBytes(to, base, codexImagesFit(ctx, p, to, body))
	if sent <= 0 {
		return nil, nil
	}
	n := sent / 4 * 3
	if k := proxycap.Learn(key, n); k < n {
		n = k
	}
	client := clientProtoOf(ctx)
	if client == "" {
		client = to
	}
	cur := body
	for range 3 {
		target := wireRoom(n)
		out, shrunk := shrinkToWire(to, base, cur, target)
		left := 0
		if wireBytes(to, base, out) > target {
			if o, k, ok := dropImagesToWire(to, base, out, target, factsOf(to, out).compact); ok {
				out, left = o, k
			}
		}
		if bytes.Equal(out, cur) {
			break
		}
		log.Printf("%s: a proxy answered a request of %s on the wire with a page; asking again fitted to %s (%d images re-encoded, %d left out)", p.Name, mb(sent), mb(wireBytes(to, base, out)), shrunk, left)
		res.Body.Close()
		next, err := s.forwardOnce(ctx, p, to, path, out, in)
		if err != nil {
			return nil, err
		}
		if next.StatusCode < 400 {
			return next, nil
		}
		res = next
		if _, ok := provider.Unsaid(peekError(res)); !ok {
			return res, nil
		}
		cur = out
	}
	size := wireBytes(to, base, cur)
	res.Body.Close()
	return s.overWireCap(p, to, client, key, size, n), nil
}
