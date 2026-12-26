package vaultstore

import "testing"

func TestIsStatePath(t *testing.T) {
	for path, want := range map[string]bool{
		".ob1":                        true,
		".ob1/vault.json":             true,
		".OB1/x":                      true,
		".Ob1/x":                      true,
		"a/.ob1/x":                    true,
		"a/b/.oB1":                    true,
		".ob1./x":                     true,
		".ob1 /x":                     true,
		"":                            false,
		"ob1/x":                       false,
		".ob1x/y":                     false,
		"notes/.ob1.md":               false,
		"x.ob1/y":                     false,
		".obsidian/plugins/x/main.js": false,
		".../x":                       false,
	} {
		if got := IsStatePath(path); got != want {
			t.Errorf("IsStatePath(%q)=%v want %v", path, got, want)
		}
	}
}
