package ssh

import "testing"

func TestIsRemote(t *testing.T) {
	for arg, want := range map[string]bool{
		"host:path":        true,
		"user@host:22:/p":  true,
		"host:":            true,
		"dir":              false,
		"./notes:old":      false,
		"/abs/with:colon":  false,
		"sub/dir:name":     false,
		"~/work/a:b":       false,
		"host:/remote/a:b": true,
	} {
		if got := IsRemote(arg); got != want {
			t.Errorf("IsRemote(%q) = %v, want %v", arg, got, want)
		}
	}
}

func TestParseDestination(t *testing.T) {
	for input, want := range map[string][2]string{
		"host:/srv/app":         {"host", "/srv/app"},
		"user@host:22:/srv/app": {"user@host:22", "/srv/app"},
		"host:~/a:b":            {"host", "~/a:b"},
		"host:2222:rel":         {"host:2222", "rel"},
		"host:rel":              {"host", "rel"},
		"host:":                 {"host", ""},
	} {
		remote, path := ParseDestination(input)
		if got := [2]string{remote, path}; got != want {
			t.Errorf("ParseDestination(%q) = %v, want %v", input, got, want)
		}
	}
}
