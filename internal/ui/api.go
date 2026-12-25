package ui

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kirillleventcov/catdrop/internal/desktop"
	"github.com/kirillleventcov/catdrop/internal/engine"
	"github.com/kirillleventcov/catdrop/internal/qr"
	"github.com/kirillleventcov/catdrop/internal/transport"
)

// Bounds on what the page may ask for.
const (
	maxPaths      = 1000
	minExpire     = time.Minute
	maxExpire     = 7 * 24 * time.Hour
	maxInvitation = 8 << 10
	maxRecipients = 1000
	maxHint       = 200 // characters
	maxAllow      = 50  // keys
)

// args returns the arguments every child starts with.
func (s *Server) args(cmd string, private bool) []string {
	a := []string{cmd, "--json", "--control", "--private=" + strconv.FormatBool(private)}
	if s.opts.ConfigPath != "" {
		a = append(a, "--config="+s.opts.ConfigPath)
	}
	return a
}

func expireArg(secs int64) (string, error) {
	d := time.Duration(secs) * time.Second
	if secs == 0 {
		d = engine.DefaultExpire
	}
	if d < minExpire || d > maxExpire {
		return "", fmt.Errorf("an invitation can last from %v to %v", minExpire, maxExpire)
	}
	return "--expire=" + d.String(), nil
}

type sendRequest struct {
	Paths []string `json:"paths"`
	// Recipients is how many people the invitation admits; 0 is anyone.
	Recipients int   `json:"recipients"`
	Private    bool  `json:"private"`
	Expire     int64 `json:"expire"` // seconds; 0 is the default
	// Hint replaces the description the recipient sees before connecting.
	Hint string `json:"hint"`
	// Allow is the public keys of the only recipients to admit.
	Allow []string `json:"allow"`
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	var req sendRequest
	if !readJSON(w, r, &req) {
		return
	}
	paths, err := checkPaths(req.Paths)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Recipients < 0 || req.Recipients > maxRecipients {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("an invitation can admit from 1 to %d people, or anyone", maxRecipients))
		return
	}
	exp, err := expireArg(req.Expire)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	args := append(s.args("send", req.Private), exp)
	if req.Recipients == 0 {
		args = append(args, "--anyone")
	} else {
		args = append(args, "--to="+strconv.Itoa(req.Recipients))
	}
	hint, err := cleanHint(req.Hint)
	if err != nil {
		writeField(w, "hint", err.Error())
		return
	}
	if hint != "" {
		args = append(args, "--hint="+hint)
	}
	allow, err := checkKeys(req.Allow)
	if err != nil {
		writeField(w, "allow", err.Error())
		return
	}
	if len(allow) > 0 {
		args = append(args, "--allow="+strings.Join(allow, ","))
	}
	args = append(append(args, "--"), paths...)

	t := &Transfer{Kind: KindSend, Phase: PhaseStarting, Recipients: req.Recipients, Anyone: req.Recipients == 0,
		Private: req.Private, ExpireSecs: req.Expire, Paths: paths}
	s.startNew(w, t, args, nil)
}

// cleanHint tidies the description a sender typed.
func cleanHint(s string) (string, error) {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > maxHint {
		return "", fmt.Errorf("a description can be up to %d characters long", maxHint)
	}
	return s, nil
}

// checkKeys checks the public keys an invitation is to be limited to, so that
// a mistyped one is caught beside the field it was typed into.
func checkKeys(keys []string) ([]string, error) {
	var out []string
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if _, err := transport.PeerKey(k).Raw(); err != nil {
			return nil, fmt.Errorf("%q is not a public key. One starts with nodekey: and is shown in the other person's settings", clip(k, 24))
		}
		out = append(out, k)
	}
	if len(out) > maxAllow {
		return nil, fmt.Errorf("an invitation can be limited to %d keys at most", maxAllow)
	}
	return out, nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

type inboxRequest struct {
	Dir string `json:"dir"`
	// Recipients is how many people may put files in; 0 is one.
	Recipients int   `json:"recipients"`
	Anyone     bool  `json:"anyone"`
	Private    bool  `json:"private"`
	Expire     int64 `json:"expire"`
	// Hint is the description people see before connecting.
	Hint string `json:"hint"`
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	var req inboxRequest
	if !readJSON(w, r, &req) {
		return
	}
	dir, err := checkDir(req.Dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	exp, err := expireArg(req.Expire)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Recipients < 0 || req.Recipients > maxRecipients {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("an inbox can take files from 1 to %d people, or anyone", maxRecipients))
		return
	}
	hint, err := cleanHint(req.Hint)
	if err != nil {
		writeField(w, "hint", err.Error())
		return
	}
	args := append(s.args("inbox", req.Private), exp)
	recipients := max(1, req.Recipients)
	if req.Anyone {
		args = append(args, "--anyone")
		recipients = 0
	} else {
		args = append(args, "--to="+strconv.Itoa(recipients))
	}
	if hint != "" {
		args = append(args, "--hint="+hint)
	}
	args = append(args, "--", dir)
	t := &Transfer{Kind: KindInbox, Phase: PhaseStarting, Recipients: recipients, Anyone: req.Anyone,
		Private: req.Private, ExpireSecs: req.Expire, Dir: dir}
	s.startNew(w, t, args, nil)
}

type openRequest struct {
	Invitation string `json:"invitation"`
	Private    bool   `json:"private"`
}

func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
	var req openRequest
	if !readJSON(w, r, &req) {
		return
	}
	inv, err := cleanInvitation(req.Invitation)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	t := &Transfer{Kind: KindGet, Phase: PhaseStarting, Private: req.Private, invitation: inv, Attempts: 1}
	s.startNew(w, t, append(s.args("get", req.Private), "-"), []string{invitationEnv + "=" + inv})
}

// cleanInvitation accepts what a person is likely to paste: the invitation
// with stray whitespace or quotes around it.
func cleanInvitation(s string) (string, error) {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "'\"`<>")
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", errors.New("paste the invitation you were given first")
	case len(s) > maxInvitation:
		return "", errors.New("that is far longer than any invitation")
	case strings.ContainsAny(s, " \t\r\n"):
		return "", errors.New("an invitation has no spaces or line breaks in it; paste just the invitation")
	case strings.HasPrefix(s, "catdrop1_"), strings.HasPrefix(s, "https://"), strings.HasPrefix(s, "http://"):
		return s, nil
	}
	return "", errors.New("that is not an invitation. One starts with catdrop1_ or is a link starting with https://")
}

// startNew registers t and starts its child, answering the request.
func (s *Server) startNew(w http.ResponseWriter, t *Transfer, args, env []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		writeError(w, http.StatusServiceUnavailable, "catdrop is quitting")
		return
	}
	s.add(t)
	if err := s.startChild(t, args, env); err != nil {
		t.finish(engine.ReasonError, "could not start catdrop: "+err.Error(), "")
		s.touch(t)
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": t.ID})
}

// transfer looks up the transfer a request names, answering the request
// itself if there is none. The caller holds s.mu.
func (s *Server) transfer(w http.ResponseWriter, r *http.Request) *Transfer {
	t := s.transfers[r.PathValue("id")]
	if t == nil {
		writeError(w, http.StatusNotFound, "there is no such transfer; it may have been dismissed")
	}
	return t
}

type dirRequest struct {
	Dir string `json:"dir"`
}

func (s *Server) handleAccept(w http.ResponseWriter, r *http.Request) {
	var req dirRequest
	if !readJSON(w, r, &req) {
		return
	}
	dir, err := checkDir(req.Dir)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transfer(w, r)
	if t == nil {
		return
	}
	c := s.children[t.ID]
	if t.Kind != KindGet || t.Phase != PhaseOffered || c == nil {
		writeError(w, http.StatusConflict, "this download is not waiting for a folder")
		return
	}
	if err := c.send(controlMsg{Cmd: "accept", Dir: dir}); err != nil {
		writeError(w, http.StatusConflict, "the download has stopped")
		return
	}
	t.Dir = dir
	t.Phase = PhaseReceiving
	s.touch(t)
	writeJSON(w, http.StatusOK, map[string]string{"dir": dir})
}

type pathsRequest struct {
	Paths []string `json:"paths"`
}

// handleUpload turns a download that found an inbox into an upload of the
// files the user chose, with the same invitation.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	var req pathsRequest
	if !readJSON(w, r, &req) {
		return
	}
	paths, err := checkPaths(req.Paths)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	files := make([]engine.FileInfo, 0, len(paths))
	for _, e := range statPaths(paths) {
		files = append(files, engine.FileInfo{Name: e.Name, Size: e.Size})
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transfer(w, r)
	if t == nil {
		return
	}
	retryPut := t.Kind == KindPut && t.Phase == PhaseEnded
	if (t.Kind != KindGet || t.Phase != PhaseDropBox) && !retryPut {
		writeError(w, http.StatusConflict, "this transfer is not waiting for files to upload")
		return
	}
	t.Kind = KindPut
	t.Phase = PhaseStarting
	t.Paths = paths
	t.End = nil
	t.Current = nil
	t.OverallDone, t.OverallTotal = 0, 0
	t.Uploaded = 0
	t.setFiles(files)
	args := append(append(s.args("put", t.Private), "--", "-"), paths...)
	if err := s.startChild(t, args, []string{invitationEnv + "=" + t.invitation}); err != nil {
		t.finish(engine.ReasonError, "could not start catdrop: "+err.Error(), "")
	}
	s.touch(t)
	writeJSON(w, http.StatusOK, map[string]string{"id": t.ID})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transfer(w, r)
	if t == nil {
		return
	}
	if s.children[t.ID] == nil {
		writeError(w, http.StatusConflict, "this transfer has already ended")
		return
	}
	s.stopChild(t)
	writeJSON(w, http.StatusOK, map[string]string{"id": t.ID})
}

// handleRetry opens the same invitation again after a download or an upload
// stopped. A download resumes into the folder it was going to, keeping what
// had arrived.
func (s *Server) handleRetry(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transfer(w, r)
	if t == nil {
		return
	}
	if (t.Kind != KindGet && t.Kind != KindPut) || t.Phase != PhaseEnded || t.invitation == "" {
		writeError(w, http.StatusConflict, "only a download or an upload that stopped can be tried again")
		return
	}
	if s.closing {
		writeError(w, http.StatusServiceUnavailable, "catdrop is quitting")
		return
	}
	t.Attempts++
	t.Phase = PhaseStarting
	t.End = nil
	t.Current = nil
	t.OverallDone = 0
	t.Saved, t.SavedCount, t.Uploaded = nil, 0, 0
	env := []string{invitationEnv + "=" + t.invitation}
	var args []string
	if t.Kind == KindGet {
		t.autoAccept = t.Dir
		args = append(s.args("get", t.Private), "-")
	} else {
		args = append(append(s.args("put", t.Private), "--", "-"), t.Paths...)
	}
	if err := s.startChild(t, args, env); err != nil {
		t.finish(engine.ReasonError, "could not start catdrop: "+err.Error(), "")
	}
	s.touch(t)
	writeJSON(w, http.StatusOK, map[string]string{"id": t.ID})
}

func (s *Server) handleDismiss(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transfer(w, r)
	if t == nil {
		return
	}
	// Ended is enough: a child that has said its last can still be exiting,
	// and its watcher no longer acts on a transfer that is gone.
	if t.active() {
		writeError(w, http.StatusConflict, "stop this transfer before dismissing it")
		return
	}
	s.remove(t.ID)
	writeJSON(w, http.StatusOK, map[string]string{"id": t.ID})
}

func (s *Server) handleCopy(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	t := s.transfer(w, r)
	if t == nil {
		s.mu.Unlock()
		return
	}
	inv := t.Invitation
	s.mu.Unlock()
	if inv == "" {
		writeError(w, http.StatusConflict, "there is no invitation to copy yet")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := s.opts.Desktop.Copy(ctx, inv); err != nil {
		writeError(w, http.StatusServiceUnavailable, "could not reach the clipboard; select the invitation and copy it by hand")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"copied": true})
}

// handleQR draws a transfer's invitation as a QR code, for opening it on a
// phone: rows of '0' and '1', which the page turns into squares. Only a link
// has one, since a phone's camera opens nothing else.
func (s *Server) handleQR(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	t := s.transfer(w, r)
	if t == nil {
		s.mu.Unlock()
		return
	}
	inv := t.Invitation
	s.mu.Unlock()
	if !strings.HasPrefix(inv, "https://") && !strings.HasPrefix(inv, "http://") {
		writeError(w, http.StatusConflict, "this invitation is not a link, so a phone cannot open it from a code")
		return
	}
	level := qr.Medium
	if len(inv) > 200 {
		level = qr.Low // fewer, larger squares
	}
	c, err := qr.Encode(inv, level)
	if err != nil {
		writeError(w, http.StatusConflict, "this invitation is too long for a code; copy it instead")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": c.Rows(), "quiet": qr.Quiet})
}

type revealRequest struct {
	// Index picks one saved or received file; -1 shows what was saved as a
	// whole.
	Index int `json:"index"`
}

func (s *Server) handleReveal(w http.ResponseWriter, r *http.Request) {
	var req revealRequest
	if !readJSON(w, r, &req) {
		return
	}
	s.mu.Lock()
	t := s.transfer(w, r)
	if t == nil {
		s.mu.Unlock()
		return
	}
	target := revealTarget(t, req.Index)
	s.mu.Unlock()
	if target == "" {
		writeError(w, http.StatusConflict, "there is nothing on disk to show yet")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := s.opts.Desktop.Reveal(ctx, target); err != nil {
		writeError(w, http.StatusServiceUnavailable, "could not open the file manager. The files are in "+target)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": target})
}

// revealTarget is what "Show in folder" shows: only ever a path the
// transfer itself reported, never one the request names.
func revealTarget(t *Transfer, index int) string {
	switch t.Kind {
	case KindInbox:
		if index >= 0 && index < len(t.Received) {
			return t.Received[index].Path
		}
		return t.Dir
	case KindGet:
		if index >= 0 && index < len(t.Saved) {
			return t.Saved[index].Path
		}
		if len(t.Saved) == 1 && t.SavedCount == 1 {
			return t.Saved[0].Path
		}
		if len(t.Saved) > 0 && t.Dir != "" {
			// Files that came as one folder: show the folder.
			first, _, nested := strings.Cut(t.Saved[0].File, "/")
			same := nested
			for _, f := range t.Saved {
				if top, _, ok := strings.Cut(f.File, "/"); !ok || top != first {
					same = false
					break
				}
			}
			if same {
				return filepath.Join(t.Dir, filepath.FromSlash(first))
			}
		}
		return t.Dir
	}
	return ""
}

type dialogRequest struct {
	// Purpose says which dialog: send-files, send-folder, upload-files,
	// upload-folder, inbox-folder, save-folder, download-folder.
	Purpose string `json:"purpose"`
}

type dialogResponse struct {
	Unavailable bool    `json:"unavailable,omitempty"`
	Cancelled   bool    `json:"cancelled,omitempty"`
	Entries     []Entry `json:"entries,omitempty"`
}

var dialogs = map[string]struct {
	folder bool
	title  string
}{
	"send-files":      {false, "Choose files to send"},
	"send-folder":     {true, "Choose a folder to send"},
	"upload-files":    {false, "Choose files to put in their inbox"},
	"upload-folder":   {true, "Choose a folder to put in their inbox"},
	"inbox-folder":    {true, "Choose where files sent to you go"},
	"save-folder":     {true, "Choose where to save the files"},
	"download-folder": {true, "Choose where downloads go"},
}

// handleDialog shows the system's file or folder dialog. It waits as long as
// the person takes; if the page goes away first, the dialog is closed.
func (s *Server) handleDialog(w http.ResponseWriter, r *http.Request) {
	var req dialogRequest
	if !readJSON(w, r, &req) {
		return
	}
	d, ok := dialogs[req.Purpose]
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown dialog")
		return
	}
	if s.opts.NoDialogs {
		writeJSON(w, http.StatusOK, dialogResponse{Unavailable: true})
		return
	}
	var paths []string
	var err error
	if d.folder {
		var p string
		if p, err = s.opts.Desktop.ChooseFolder(r.Context(), d.title); err == nil {
			paths = []string{p}
		}
	} else {
		paths, err = s.opts.Desktop.ChooseFiles(r.Context(), d.title)
	}
	switch {
	case errors.Is(err, desktop.ErrUnavailable):
		writeJSON(w, http.StatusOK, dialogResponse{Unavailable: true})
	case errors.Is(err, desktop.ErrCancelled):
		writeJSON(w, http.StatusOK, dialogResponse{Cancelled: true})
	case err != nil:
		if r.Context().Err() != nil {
			return
		}
		// A dialog that failed is as good as none: the page offers typing.
		writeJSON(w, http.StatusOK, dialogResponse{Unavailable: true})
	default:
		writeJSON(w, http.StatusOK, dialogResponse{Entries: statPaths(paths)})
	}
}

func (s *Server) handleStat(w http.ResponseWriter, r *http.Request) {
	var req pathsRequest
	if !readJSON(w, r, &req) {
		return
	}
	if len(req.Paths) > maxPaths {
		writeError(w, http.StatusBadRequest, "too many paths")
		return
	}
	var out []Entry
	for _, p := range req.Paths {
		abs, err := expandPath(p)
		if err != nil {
			out = append(out, Entry{Path: p, Name: p, Error: err.Error()})
			continue
		}
		out = append(out, statPaths([]string{abs})...)
	}
	writeJSON(w, http.StatusOK, map[string][]Entry{"entries": out})
}

// Entry is one file or folder the user chose, as the page lists it.
type Entry struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	Dir   bool   `json:"dir,omitempty"`
	Size  uint64 `json:"size"`
	Files int    `json:"files,omitempty"`
	// Approx says a folder was too large to count in full.
	Approx bool   `json:"approx,omitempty"`
	Error  string `json:"error,omitempty"`
}

// statPaths describes each path, counting what is in folders, within a time
// bound so that choosing a huge folder does not hang the page.
func statPaths(paths []string) []Entry {
	out := make([]Entry, 0, len(paths))
	deadline := time.Now().Add(2 * time.Second)
	for _, p := range paths {
		e := Entry{Path: p, Name: filepath.Base(p)}
		fi, err := os.Stat(p)
		switch {
		case err != nil:
			e.Error = describeStatError(err)
		case fi.IsDir():
			e.Dir = true
			filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if time.Now().After(deadline) {
					e.Approx = true
					return fs.SkipAll
				}
				if d.Type().IsRegular() {
					if info, err := d.Info(); err == nil {
						e.Files++
						e.Size += uint64(info.Size())
					}
				}
				return nil
			})
		case !fi.Mode().IsRegular():
			e.Error = "not a regular file"
		default:
			e.Size = uint64(fi.Size())
		}
		out = append(out, e)
	}
	return out
}

func describeStatError(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "nothing is there"
	case errors.Is(err, fs.ErrPermission):
		return "catdrop is not allowed to read it"
	}
	return err.Error()
}

// expandPath makes a typed path absolute: '~' is the home folder, and a
// relative path is refused, since there is no folder it would obviously be
// relative to.
func expandPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, "'\"")
	if p == "" {
		return "", errors.New("no path given")
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%s is not a full path; start it with / or ~", p)
	}
	return filepath.Clean(p), nil
}

// checkPaths expands and checks the files or folders to send.
func checkPaths(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, errors.New("add at least one file or folder first")
	}
	if len(in) > maxPaths {
		return nil, fmt.Errorf("at most %d files and folders at once; put them in a folder and send that", maxPaths)
	}
	out := make([]string, 0, len(in))
	for _, p := range in {
		abs, err := expandPath(p)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(abs); err != nil {
			return nil, fmt.Errorf("%s: %s", abs, describeStatError(err))
		}
		out = append(out, abs)
	}
	return out, nil
}

// checkDir expands a folder to receive into, creating it if it is missing.
func checkDir(p string) (string, error) {
	abs, err := expandPath(p)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(abs, 0o700); err != nil {
			return "", fmt.Errorf("could not create %s: %v", abs, err)
		}
	case err != nil:
		return "", fmt.Errorf("%s: %s", abs, describeStatError(err))
	case !fi.IsDir():
		return "", fmt.Errorf("%s is a file, not a folder", abs)
	}
	return abs, nil
}
