package config

import (
	"os"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/secret"
)

func TestPingURL(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	if u, err := PingURL(p); err != nil || !u.Empty() {
		t.Fatalf("pings are not off by default: %v", err)
	}
	u, err := ParsePingURL(" https://ping.example/sample-id\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := SavePingURL(p, u); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p.PingFile()); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %o", fi.Mode().Perm())
	}
	if got, err := PingURL(p); err != nil || got.Reveal() != "https://ping.example/sample-id" {
		t.Errorf("read back wrongly: %v", err)
	}
	for range 2 { // turning it off twice is fine
		if err := SavePingURL(p, secret.Value{}); err != nil {
			t.Fatal(err)
		}
	}
	if u, err := PingURL(p); err != nil || !u.Empty() {
		t.Errorf("still on: %v", err)
	}
}

func TestBadPingURLsAreNotRepeated(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	for _, in := range []string{"", "sample-id", "ftp://sample-id/", "https://", "https:///sample-id", "https://a/%zzsample-id", "https://a b/sample-id"} {
		if _, err := ParsePingURL(in); err == nil || strings.Contains(err.Error(), "sample-id") {
			t.Errorf("%q: %v", in, err)
		}
	}
	for _, raw := range []string{`{"url":"sample-id"}`, `{"url":sample-id`} {
		_ = os.WriteFile(p.PingFile(), []byte(raw), 0o600)
		if u, err := PingURL(p); err == nil || !u.Empty() || strings.Contains(err.Error(), "sample-id") {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
