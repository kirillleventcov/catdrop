//go:build !js

// Package desktop is catdrop's handful of dealings with the desktop it runs
// on: asking the user to choose files in the system's own dialog, copying an
// invitation to the clipboard, opening a page in the browser, and showing a
// received file in the file manager.
//
// Every one of them runs a small program the operating system already ships
// (osascript, zenity, PowerShell and the like) rather than linking a GUI
// toolkit. That keeps catdrop a plain 'go build' with no C compiler, at the
// cost that a machine without those programs has no dialog: callers must be
// ready for ErrUnavailable and offer another way, such as typing a path.
package desktop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// ErrUnavailable means this machine has no program to do what was asked.
var ErrUnavailable = errors.New("desktop: not available on this machine")

// ErrCancelled means the user dismissed a dialog without choosing.
var ErrCancelled = errors.New("desktop: cancelled")

// goos is runtime.GOOS, replaceable in tests.
var goos = runtime.GOOS

// lookPath is exec.LookPath, replaceable in tests.
var lookPath = exec.LookPath

// command is one external program to try, and how to read its answer.
type command struct {
	name string
	args []string
	env  []string // added to the environment
	// cancelCodes are the exit codes that mean the user dismissed a dialog.
	cancelCodes []int
}

// jxaChoose is the macOS dialog script. kind is "chooseFile" or
// "chooseFolder". It prints one chosen path per line, and nothing at all if
// the user cancelled (AppleScript's error -128).
//
// activate brings the dialog to the front; without it the dialog can open
// behind the terminal or the browser the request came from.
const jxaChoose = `function run(argv) {
  const app = Application.currentApplication();
  app.includeStandardAdditions = true;
  app.activate();
  const opts = {withPrompt: argv[1]};
  if (argv[0] === "chooseFile") opts.multipleSelectionsAllowed = true;
  let got;
  try {
    got = app[argv[0]](opts);
  } catch (e) {
    if (e.errorNumber === -128) return "";
    throw e;
  }
  if (!Array.isArray(got)) got = [got];
  return got.map(function (p) { return p.toString(); }).join("\n");
}`

// psChoose is the Windows dialog script, with the title passed in the
// environment so that no quoting of it is ever needed.
const psChooseFiles = `[Console]::OutputEncoding = [Text.Encoding]::UTF8
Add-Type -AssemblyName System.Windows.Forms
$d = New-Object System.Windows.Forms.OpenFileDialog
$d.Multiselect = $true
$d.Title = $env:CATDROP_DIALOG_TITLE
if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { $d.FileNames -join "` + "`n" + `" }`

const psChooseFolder = `[Console]::OutputEncoding = [Text.Encoding]::UTF8
Add-Type -AssemblyName System.Windows.Forms
$d = New-Object System.Windows.Forms.FolderBrowserDialog
$d.Description = $env:CATDROP_DIALOG_TITLE
if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { $d.SelectedPath }`

// chooseCommands returns the programs that can show a file or folder dialog
// on this system, best first.
func chooseCommands(folder bool, title string) []command {
	home, _ := os.UserHomeDir()
	switch goos {
	case "darwin":
		kind := "chooseFile"
		if folder {
			kind = "chooseFolder"
		}
		return []command{{name: "osascript", args: []string{"-l", "JavaScript", "-e", jxaChoose, kind, title}}}
	case "windows":
		script := psChooseFiles
		if folder {
			script = psChooseFolder
		}
		return []command{{
			name: "powershell",
			args: []string{"-NoProfile", "-STA", "-Command", script},
			env:  []string{"CATDROP_DIALOG_TITLE=" + title},
		}}
	default:
		zenity := command{name: "zenity", args: []string{"--file-selection", "--title=" + title}, cancelCodes: []int{1}}
		kdialog := command{name: "kdialog", args: []string{"--title", title}, cancelCodes: []int{1}}
		if folder {
			zenity.args = append(zenity.args, "--directory")
			kdialog.args = append(kdialog.args, "--getexistingdirectory", home)
		} else {
			zenity.args = append(zenity.args, "--multiple", "--separator=\n")
			kdialog.args = append(kdialog.args, "--getopenfilename", home, "--multiple", "--separate-output")
		}
		return []command{zenity, kdialog}
	}
}

// ChooseFiles shows the system's file dialog and returns the files chosen.
func ChooseFiles(ctx context.Context, title string) ([]string, error) {
	return choose(ctx, chooseCommands(false, title))
}

// ChooseFolder shows the system's folder dialog and returns the folder chosen.
func ChooseFolder(ctx context.Context, title string) (string, error) {
	paths, err := choose(ctx, chooseCommands(true, title))
	if err != nil {
		return "", err
	}
	return paths[0], nil
}

func choose(ctx context.Context, cmds []command) ([]string, error) {
	c, err := firstAvailable(cmds)
	if err != nil {
		return nil, err
	}
	out, err := run(ctx, c, nil)
	if err != nil {
		return nil, err
	}
	paths := parsePaths(out)
	if len(paths) == 0 {
		return nil, ErrCancelled
	}
	return paths, nil
}

// parsePaths reads one path per line, as every dialog program above prints
// them, and keeps only absolute ones: anything else is not a path a dialog
// chose, and passing it on would resolve against the working directory.
func parsePaths(out []byte) []string {
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || !filepath.IsAbs(line) {
			continue
		}
		paths = append(paths, filepath.Clean(line))
	}
	return paths
}

func firstAvailable(cmds []command) (command, error) {
	for _, c := range cmds {
		if _, err := lookPath(c.name); err == nil {
			return c, nil
		}
	}
	return command{}, ErrUnavailable
}

func run(ctx context.Context, c command, stdin []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.name, c.args...)
	cmd.Env = append(os.Environ(), c.env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		for _, code := range c.cancelCodes {
			if ee.ExitCode() == code {
				return nil, ErrCancelled
			}
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("desktop: %s: %s", c.name, firstLine(msg))
		}
	}
	return nil, fmt.Errorf("desktop: %s: %w", c.name, err)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Copy puts text on the clipboard.
func Copy(ctx context.Context, text string) error {
	var cmds []command
	switch goos {
	case "darwin":
		cmds = []command{{name: "pbcopy"}}
	case "windows":
		cmds = []command{{name: "clip"}}
	default:
		cmds = []command{
			{name: "wl-copy"},
			{name: "xclip", args: []string{"-selection", "clipboard"}},
			{name: "xsel", args: []string{"--clipboard", "--input"}},
		}
	}
	c, err := firstAvailable(cmds)
	if err != nil {
		return err
	}
	_, err = run(ctx, c, []byte(text))
	return err
}

// OpenURL opens a page in the user's browser.
func OpenURL(ctx context.Context, url string) error {
	// The system's opener runs whatever it is given: a path to a program
	// as readily as a web address. Only web addresses are for it.
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return errors.New("desktop: only http and https addresses can be opened")
	}
	var cmds []command
	switch goos {
	case "darwin":
		cmds = []command{{name: "open", args: []string{url}}}
	case "windows":
		cmds = []command{{name: "rundll32", args: []string{"url.dll,FileProtocolHandler", url}}}
	default:
		cmds = []command{{name: "xdg-open", args: []string{url}}}
	}
	c, err := firstAvailable(cmds)
	if err != nil {
		return err
	}
	_, err = run(ctx, c, nil)
	return err
}

// Reveal shows a file or folder in the system's file manager.
func Reveal(ctx context.Context, path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("desktop: %w", err)
	}
	var cmds []command
	switch goos {
	case "darwin":
		cmds = []command{{name: "open", args: []string{"-R", path}}}
	case "windows":
		// explorer exits 1 even when it succeeds. It splits its own
		// arguments at commas, so a path with one in it cannot be
		// selected; the folder that holds it is opened instead.
		arg := "/select," + path
		if strings.Contains(path, ",") {
			arg = filepath.Dir(path)
		}
		cmds = []command{{name: "explorer", args: []string{arg}, cancelCodes: []int{1}}}
	default:
		// There is no portable way to select a file; open what holds it.
		if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
			path = filepath.Dir(path)
		}
		cmds = []command{{name: "xdg-open", args: []string{path}}}
	}
	c, err := firstAvailable(cmds)
	if err != nil {
		return err
	}
	if _, err = run(ctx, c, nil); errors.Is(err, ErrCancelled) {
		return nil
	}
	return err
}
