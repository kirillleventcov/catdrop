//go:build !js

package desktop

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestParsePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the paths below are Unix paths")
	}
	got := parsePaths([]byte("/a/b.txt\n/c d/e\r\n\nrelative/x\n/f/../g\n"))
	want := []string{"/a/b.txt", "/c d/e", "/g"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := parsePaths(nil); got != nil {
		t.Errorf("no output parsed to %q", got)
	}
}

func TestChooseCommandsPerSystem(t *testing.T) {
	defer func(old string) { goos = old }(goos)
	for _, tc := range []struct {
		os    string
		names []string
	}{
		{"darwin", []string{"osascript"}},
		{"windows", []string{"powershell"}},
		{"linux", []string{"zenity", "kdialog"}},
		{"freebsd", []string{"zenity", "kdialog"}},
	} {
		goos = tc.os
		for _, folder := range []bool{false, true} {
			var names []string
			for _, c := range chooseCommands(folder, "Pick") {
				names = append(names, c.name)
			}
			if !reflect.DeepEqual(names, tc.names) {
				t.Errorf("%s folder=%v: %q, want %q", tc.os, folder, names, tc.names)
			}
		}
	}
}

func TestUnavailable(t *testing.T) {
	defer func(old func(string) (string, error)) { lookPath = old }(lookPath)
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }

	if _, err := ChooseFiles(context.Background(), "x"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("ChooseFiles: %v, want ErrUnavailable", err)
	}
	if _, err := ChooseFolder(context.Background(), "x"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("ChooseFolder: %v, want ErrUnavailable", err)
	}
	if err := Copy(context.Background(), "x"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Copy: %v, want ErrUnavailable", err)
	}
	if err := OpenURL(context.Background(), "http://127.0.0.1/"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("OpenURL: %v, want ErrUnavailable", err)
	}
}

// fakeProgram writes a shell script named name into a fresh directory that is
// put first on PATH, and returns nothing: the script is found by name.
func fakeProgram(t *testing.T, name, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestChooseReadsDialogOutput(t *testing.T) {
	defer func(old string) { goos = old }(goos)
	goos = "linux"
	fakeProgram(t, "zenity", `printf '/tmp/one\n/tmp/two words\n'`)

	got, err := ChooseFiles(context.Background(), "Pick")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/tmp/one", "/tmp/two words"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestChooseCancelled(t *testing.T) {
	defer func(old string) { goos = old }(goos)
	goos = "linux"

	fakeProgram(t, "zenity", `exit 1`)
	if _, err := ChooseFiles(context.Background(), "Pick"); !errors.Is(err, ErrCancelled) {
		t.Errorf("a dialog that exits 1: %v, want ErrCancelled", err)
	}

	// macOS reports a cancel as success with no output.
	fakeProgram(t, "zenity", `exit 0`)
	if _, err := ChooseFolder(context.Background(), "Pick"); !errors.Is(err, ErrCancelled) {
		t.Errorf("a dialog that prints nothing: %v, want ErrCancelled", err)
	}
}

func TestChooseReportsFailure(t *testing.T) {
	defer func(old string) { goos = old }(goos)
	goos = "linux"
	fakeProgram(t, "zenity", `echo 'cannot open display' >&2; exit 5`)

	_, err := ChooseFiles(context.Background(), "Pick")
	if err == nil || errors.Is(err, ErrCancelled) || !strings.Contains(err.Error(), "cannot open display") {
		t.Errorf("got %v, want the program's own message", err)
	}
}

func TestCopyPipesText(t *testing.T) {
	defer func(old string) { goos = old }(goos)
	goos = "linux"
	out := filepath.Join(t.TempDir(), "clip")
	fakeProgram(t, "wl-copy", `cat > '`+out+`'`)

	if err := Copy(context.Background(), "catdrop1_abc"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "catdrop1_abc" {
		t.Errorf("the clipboard program received %q (%v)", got, err)
	}
}

// TestMacDialogScriptCompiles checks the JXA source for syntax errors without
// showing a dialog.
func TestMacDialogScriptCompiles(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("osacompile is macOS only")
	}
	if _, err := exec.LookPath("osacompile"); err != nil {
		t.Skip("no osacompile")
	}
	out := filepath.Join(t.TempDir(), "choose.scpt")
	b, err := exec.Command("osacompile", "-l", "JavaScript", "-o", out, "-e", jxaChoose).CombinedOutput()
	if err != nil {
		t.Fatalf("the dialog script does not compile: %v\n%s", err, b)
	}
}
