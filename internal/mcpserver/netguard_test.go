package mcpserver

import "testing"

func TestParseHTTPURL(t *testing.T) {
	cases := []struct {
		raw  string
		host string
		ok   bool
	}{
		{"https://example.com/a?b=1", "example.com", true},
		{"http://example.com:8080/x", "example.com", true},
		{"https://[::1]/x", "::1", true},
		{"file:///etc/passwd", "", false},
		{"ftp://example.com/x", "", false},
		{"https://", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		_, host, err := parseHTTPURL(c.raw)
		if (err == nil) != c.ok {
			t.Fatalf("%q: err=%v, want ok=%v", c.raw, err, c.ok)
		}
		if c.ok && host != c.host {
			t.Fatalf("%q: host=%q, want %q", c.raw, host, c.host)
		}
	}
}

func TestIsPrivateIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.1.2.3", "10.0.0.1", "172.16.0.1", "172.31.255.255",
		"192.168.1.1", "169.254.169.254", "100.64.0.1", "198.18.0.1",
		"0.0.0.0", "240.0.0.1", "::1", "fd00::1", "fe80::1", "::",
		"::ffff:127.0.0.1",
	}
	for _, h := range blocked {
		if !isPrivateIP(h) {
			t.Fatalf("%q should be blocked", h)
		}
	}
	public := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700:4700::1111", "example.com", "example.com"}
	for _, h := range public {
		if isPrivateIP(h) {
			t.Fatalf("%q should be public", h)
		}
	}
}

func TestTimingSafeEqual(t *testing.T) {
	if !timingSafeEqual("abc", "abc") {
		t.Fatal("equal strings should match")
	}
	if timingSafeEqual("abc", "abd") {
		t.Fatal("different strings should not match")
	}
	if timingSafeEqual("abc", "abcd") {
		t.Fatal("different lengths should not match")
	}
	if timingSafeEqual("", "") {
		// 空串相等但调用方 matchesOwner 已先拦空值；这里只确认函数本身行为。
		t.Log("empty strings compare equal at this layer (caller guards)")
	}
}
