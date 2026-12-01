package main

import "testing"

// Only the upgrades install main's versions file, so only they need
// -baseline.
func TestInstallsMain(t *testing.T) {
	t.Chdir("..")
	all, err := scenarios()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range all {
		got, err := installsMain(name)
		if want := name == "upgrade" || name == "upgrade-kvm"; err != nil || got != want {
			t.Errorf("installsMain(%s) = %t, %v; want %t", name, got, err, want)
		}
	}
}
