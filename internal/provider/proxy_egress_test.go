package provider

import (
	"testing"

	"github.com/yetone/magpie/internal/settings"
)

func TestEgressProxied(t *testing.T) {
	was := settings.Load()
	t.Cleanup(func() { settings.Save(was) })
	writeProviders(t, []Provider{
		{ID: "px", Chat: "https://open.bigmodel.cn/api/paas/v4", Proxy: "http://127.0.0.1:9"},
		{ID: "owned", Chat: "https://open.bigmodel.cn/api/paas/v4"},
		{ID: "directed", Chat: "https://open.bigmodel.cn/api/paas/v4", Proxy: "direct"},
	})
	// no proxy anywhere: only the provider's own counts
	if err := settings.Save(settings.Settings{Proxy: "direct"}); err != nil {
		t.Fatal(err)
	}
	if !EgressProxied("px") {
		t.Fatal("a provider's own proxy isn't an egress proxy")
	}
	if EgressProxied("owned") || EgressProxied("directed") {
		t.Fatal("a provider that goes direct reads as proxied")
	}
	// the settings' proxy covers every provider that doesn't say direct
	if err := settings.Save(settings.Settings{Proxy: "http://127.0.0.1:9"}); err != nil {
		t.Fatal(err)
	}
	if !EgressProxied("owned") {
		t.Fatal("the settings' proxy isn't read")
	}
	if EgressProxied("directed") {
		t.Fatal("a provider's direct choice was overridden by the settings' proxy")
	}
	if EgressProxied("nobody") {
		t.Fatal("a provider that isn't stored reads as proxied")
	}
}
