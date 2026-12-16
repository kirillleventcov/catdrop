package ui

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
)

// The tests run transfers against a fake catdrop: this test binary, started
// again with fakeEnv set, which plays a short script for the command it is
// given instead of touching any network.
const (
	fakeEnv     = "CATDROP_UI_FAKE"      // the behaviour to play
	fakeRecord  = "CATDROP_UI_FAKE_FILE" // where the fake writes its args and environment
	fakeDropBox = "catdrop1_dropbox"     // an invitation the fake treats as an inbox
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeEnv); mode != "" {
		os.Exit(fakeChild(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeCommand is a CommandFunc that starts the fake with mode.
func fakeCommand(t *testing.T, mode string) (CommandFunc, string) {
	record := filepath.Join(t.TempDir(), "record.json")
	return func(args, env []string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], args...)
		cmd.Env = append(append(baseEnv(), env...), fakeEnv+"="+mode, fakeRecord+"="+record)
		return cmd
	}, record
}

type fakeRecordData struct {
	Args       []string `json:"args"`
	Invitation string   `json:"invitation"`
}

func readRecord(t *testing.T, path string) fakeRecordData {
	t.Helper()
	var r fakeRecordData
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil && json.Unmarshal(b, &r) == nil {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("the fake child left no record: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func fakeChild(mode string, args []string) int {
	rec, _ := json.Marshal(fakeRecordData{Args: args, Invitation: os.Getenv(invitationEnv)})
	os.WriteFile(os.Getenv(fakeRecord), rec, 0o600)

	out := json.NewEncoder(os.Stdout)
	emit := func(ev engine.Event) { out.Encode(ev) }
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	switch mode {
	case "crash":
		fmt.Fprintln(os.Stderr, "catdrop: there is no relay to use. Add a registry of public nodes with 'catdrop nodes add <url>'")
		return 1
	case "stubborn":
		emit(engine.Event{Event: engine.EvInvitation, Invitation: "catdrop1_stubborn", Kind: "direct", ExpiresAt: time.Now().Add(time.Hour).Unix(), Recipients: 1})
		for range lines {
		}
		time.Sleep(time.Hour) // ignores the closed stdin; only a kill ends it
		return 0
	}

	cmd := args[0]
	switch cmd {
	case "send", "inbox":
		if cmd == "send" {
			emit(engine.Event{Event: engine.EvHashing, File: "a.txt", Done: 5, Total: 5})
			emit(engine.Event{Event: engine.EvOffer, Mode: "send", Files: []engine.FileInfo{{Name: "a.txt", Size: 5}}, TotalSize: 5})
		}
		emit(engine.Event{Event: engine.EvLog, Level: "warn", Message: "a warning for the page"})
		emit(engine.Event{Event: engine.EvNetwork, Relay: []string{"127.0.0.1"}})
		emit(engine.Event{Event: engine.EvInvitation, Invitation: "catdrop1_fake", Kind: "direct", ExpiresAt: time.Now().Add(time.Hour).Unix(), Recipients: 1})
		for range lines {
		}
		emit(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonInterrupted})
		return 1

	case "get":
		emit(engine.Event{Event: engine.EvOpened, Hint: "1 file(s), <b>5 B</b>"})
		emit(engine.Event{Event: engine.EvConnecting})
		if os.Getenv(invitationEnv) == fakeDropBox {
			emit(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonError,
				Message: "this invitation is a drop box: it accepts files and offers none. Send it some with 'catdrop put'"})
			return 1
		}
		emit(engine.Event{Event: engine.EvManifest, Mode: "send", Files: []engine.FileInfo{{Name: "a.txt", Size: 5}}, TotalSize: 5})
		for l := range lines {
			var m controlMsg
			json.Unmarshal([]byte(l), &m)
			switch m.Cmd {
			case "accept":
				emit(engine.Event{Event: engine.EvProgress, File: "a.txt", Done: 5, Total: 5, OverallDone: 5, OverallTotal: 5})
				emit(engine.Event{Event: engine.EvSaved, File: "a.txt", Path: filepath.Join(m.Dir, "a.txt")})
				emit(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonComplete})
				return 0
			case "cancel":
				emit(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonInterrupted, Message: "cancelled"})
				return 1
			}
		}
		emit(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonInterrupted, Message: "interrupted"})
		return 1

	case "put":
		emit(engine.Event{Event: engine.EvOpened})
		emit(engine.Event{Event: engine.EvConnecting})
		emit(engine.Event{Event: engine.EvManifest, Mode: "receive"})
		emit(engine.Event{Event: engine.EvUploaded, File: "a.txt"})
		emit(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonComplete})
		return 0
	}
	fmt.Fprintln(os.Stderr, "catdrop: unknown command "+strings.Join(args, " "))
	return 1
}
