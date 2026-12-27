package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseFlags(t *testing.T) {
	ok := []string{"-client-id", "x", "-installation-id", "1", "-key", "k"}
	for _, c := range []struct {
		args  []string
		valid bool
	}{
		{append([]string{"-repo", "o/r"}, ok...), true},
		{append([]string{"-repo", "o"}, ok...), false},
		{append([]string{"-repo", "o/r/x"}, ok...), false},
		{append([]string{"-repo", "/r"}, ok...), false},
		{append([]string{"-repo", "o/r", "-max-runners", "0"}, ok...), false},
		{[]string{"-repo", "o/r"}, false},
	} {
		if _, err := parseFlags(c.args); (err == nil) != c.valid {
			t.Errorf("%v: err = %v, want valid = %v", c.args, err, c.valid)
		}
	}
}

func TestReadKeyRefusesSharedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := readKey(path); err != nil || key != "secret" {
		t.Fatalf("got %q, %v", key, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readKey(path); err == nil {
		t.Fatal("want error for a key other users can read")
	}
}
