package proxycap

import "testing"

func TestLearnAndHostCap(t *testing.T) {
	restore := UseForTests(nil)
	defer restore()
	if Learn("px:8080|chatgpt.com", 1_000_000) != 1_000_000 {
		t.Fatal("Learn didn't keep the cap")
	}
	Learn("px:8080|chatgpt.com", 1_300_000)
	if Of("px:8080|chatgpt.com") != 1_000_000 {
		t.Fatal("a larger refusal raised the cap")
	}
	Learn("other:8080|chatgpt.com", 800_000)
	if HostCap("chatgpt.com") != 800_000 {
		t.Fatalf("HostCap = %d, want the least for the host", HostCap("chatgpt.com"))
	}
	if HostCap("api.example.com") != 0 {
		t.Fatal("HostCap read another host's cap")
	}
}
