// Package proxycap keeps the caps a proxy places on one request's bytes,
// learned as the proxy refuses a request over its size (the gateway's
// wire_cap.go), by the proxy and the host it was asked for
// ("proxy|host"). The caps are kept in proxy-caps.json beside settings.json
// so that a model's compaction window, written by the agent, reads what the
// gateway learned; a user may write one there by hand, before the first
// refusal, as {"proxysg.huawei.com:8080|chatgpt.com": 1000000}.
package proxycap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/yetone/magpie/internal/settings"
)

var (
	mu     sync.Mutex
	loaded bool
	caps   = map[string]int{}
)

// Path is where the caps are kept.
func Path() string { return filepath.Join(filepath.Dir(settings.Path()), "proxy-caps.json") }

// Of is the cap learned for the proxy and host key names, 0 when none was.
func Of(key string) int {
	mu.Lock()
	defer mu.Unlock()
	loadLocked()
	return caps[key]
}

// HostCap is the least cap learned for host, whichever proxy it was asked
// through: what a model whose requests go to host is fitted under. 0 when
// none was.
func HostCap(host string) int {
	mu.Lock()
	defer mu.Unlock()
	loadLocked()
	least := 0
	for k, n := range caps {
		i := strings.IndexByte(k, '|')
		if i < 0 || !strings.EqualFold(k[i+1:], host) || n <= 0 {
			continue
		}
		if least == 0 || n < least {
			least = n
		}
	}
	return least
}

// Learn keeps the smaller of n and the cap known for key, and writes the
// caps down, so that the next magpie run and the agent's window read it.
func Learn(key string, n int) int {
	if key == "" || n <= 0 {
		return 0
	}
	mu.Lock()
	defer mu.Unlock()
	loadLocked()
	if old := caps[key]; old > 0 && old <= n {
		return old
	}
	caps[key] = n
	saveLocked()
	return n
}

// UseForTests replaces what is kept with m, for a test, and returns what
// puts it back.
func UseForTests(m map[string]int) (restore func()) {
	mu.Lock()
	defer mu.Unlock()
	was := caps
	caps = map[string]int{}
	for k, n := range m {
		caps[k] = n
	}
	loaded = true
	return func() {
		mu.Lock()
		caps = was
		mu.Unlock()
	}
}

func loadLocked() {
	if loaded {
		return
	}
	loaded = true
	b, err := os.ReadFile(Path())
	if err != nil {
		return
	}
	m := map[string]int{}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	for k, n := range m {
		if n > 0 {
			caps[k] = n
		}
	}
}

// saveLocked writes the caps through a temp file and a rename, as another
// process may be reading the file.
func saveLocked() {
	b, err := json.Marshal(caps)
	if err != nil {
		return
	}
	p := Path()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "proxy-caps-*.json")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(name)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return
	}
	if err := os.Rename(name, p); err != nil {
		os.Remove(name)
	}
}
