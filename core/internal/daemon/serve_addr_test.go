package daemon

import "testing"

// TestNormalizeServeAddrAllowsExplicitCrossMachineBinding 覆盖 `serve --listen` 的
// 显式跨机监听：0.0.0.0 / 具体内网 IP 可显式传入，缺端口与非法端口仍拒绝。
func TestNormalizeServeAddrAllowsExplicitCrossMachineBinding(t *testing.T) {
	accepted := map[string]string{
		"127.0.0.1:7420":   "127.0.0.1:7420",
		"localhost:7420":   "localhost:7420",
		"0.0.0.0:7420":     "0.0.0.0:7420",
		"192.168.1.5:7420": "192.168.1.5:7420",
		"[::]:7420":        "[::]:7420",
		"127.0.0.1:0":      "127.0.0.1:0",
	}
	for raw, want := range accepted {
		got, err := NormalizeServeAddr(raw)
		if err != nil {
			t.Fatalf("NormalizeServeAddr(%q) = error %v, want %q", raw, err, want)
		}
		if got != want {
			t.Fatalf("NormalizeServeAddr(%q) = %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{"", "0.0.0.0", ":7420", "0.0.0.0:notaport", "0.0.0.0:70000", "bad host:7420"} {
		if _, err := NormalizeServeAddr(raw); err == nil {
			t.Fatalf("NormalizeServeAddr(%q) unexpectedly succeeded", raw)
		}
	}
}
