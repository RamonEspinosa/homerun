//go:build linux

package rootless

import "testing"

func TestOnlyNamedReposAreAllowed(t *testing.T) {
	n := New(t.TempDir(), nil, []string{"o/r", "org"})
	for target, want := range map[string]bool{"o/r": true, "O/R": true, "o/other": false, "o": false, "org": false, "org/any": false, "": false} {
		if got := n.Allow(target) == nil; got != want {
			t.Errorf("%q: allowed %v", target, got)
		}
	}
	if New(t.TempDir(), nil, nil).Allow("o/r") == nil {
		t.Error("a repo was allowed although none was named")
	}
}
