package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

// fakeCommands puts shell scripts in front of $PATH.
func fakeCommands(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestLoadImage(t *testing.T) {
	const endless = "exec cat /dev/zero"
	got := filepath.Join(t.TempDir(), "image")
	for _, c := range []struct {
		name, docker, ssh string
		code, message     string
	}{
		{"ok", "echo the image", "gzip -dc > " + got, "", ""},
		{"the connection drops", endless, "head -c 1000 >/dev/null; echo gone >&2; exit 255", proto.CodeSSH, "ssh connection failed"},
		{"no room on the server", endless, "head -c 1000 >/dev/null; echo no space left >&2; exit 1", proto.CodeUpload, "docker load on the server failed"},
		{"no such image", "echo no such image >&2; exit 1", "gzip -dc >/dev/null; exit 1", proto.CodeUpload, "docker save failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeCommands(t, map[string]string{"docker": c.docker, "ssh": c.ssh})
			done := make(chan error, 1)
			go func() { done <- (&Remote{Target: "test"}).LoadImage("x") }()
			var err error
			select {
			case err = <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("it hangs")
			}
			if c.code == "" {
				if b, _ := os.ReadFile(got); err != nil || string(b) != "the image\n" {
					t.Fatalf("got %q, %v", b, err)
				}
				return
			}
			var e *proto.Error
			if !errors.As(err, &e) || e.Code != c.code || !strings.Contains(e.Message, c.message) || e.Logs == "" {
				t.Fatalf("got %#v", err)
			}
		})
	}
}
