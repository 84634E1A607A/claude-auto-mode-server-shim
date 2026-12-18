package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadPrompts(t *testing.T) {
	d := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path string, want promptSet) {
		t.Helper()
		got, err := loadPrompts(path)
		if err != nil || got != want {
			t.Fatalf("prompt mismatch for %q, err=%v", path, err)
		}
	}
	check("", promptSet{systemPrompt, screenPrompt, reviewPrompt})
	write("system.txt", "my policy")
	check(filepath.Join(d, "system.txt"), promptSet{"my policy", screenPrompt, reviewPrompt})
	if _, err := loadPrompts(d); err == nil {
		t.Fatal("accepted incomplete prompt directory")
	}
	write("screen.txt", "my screen")
	write("review.txt", "my review")
	check(d, promptSet{"my policy", "my screen", "my review"})
	write("review.txt", "   ")
	if _, err := loadPrompts(d); err == nil {
		t.Fatal("accepted blank review")
	}
}
