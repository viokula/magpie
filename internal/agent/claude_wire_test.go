package agent

import (
	"testing"

	"github.com/yetone/magpie/internal/settings"
)

func TestWireWindow(t *testing.T) {
	was := settings.Load()
	t.Cleanup(func() { settings.Save(was) })
	// no cap known: a model keeps its own window
	if err := settings.Save(settings.Settings{Proxy: "http://127.0.0.1:9"}); err != nil {
		t.Fatal(err)
	}
	if n := wireWindow("codex/gpt-6.2-sol"); n != 0 {
		t.Fatalf("wireWindow with no cap = %d", n)
	}
	// a cap named, but the model's provider isn't one magpie stores: its
	// egress is unknown, so nothing is written
	if err := settings.Save(settings.Settings{Proxy: "http://127.0.0.1:9"}); err != nil {
		t.Fatal(err)
	}
	if n := wireWindow("nobody/gpt-6.2-sol"); n != 0 {
		t.Fatalf("wireWindow for an unknown provider = %d", n)
	}
	// the user's own threshold wins over the cap
	if err := settings.Save(settings.Settings{Proxy: "http://127.0.0.1:9", ModelCompacts: map[string]int{"codex/*": 300_000}}); err != nil {
		t.Fatal(err)
	}
	if n := wireWindow("codex/gpt-6.2-sol"); n != 0 {
		t.Fatalf("wireWindow overrode the user's threshold: %d", n)
	}
}
