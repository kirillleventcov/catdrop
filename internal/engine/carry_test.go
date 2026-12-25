//go:build !js

package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReconnectCarriesOn cuts the connection in the middle of a file. A new
// one has to be made, under the same identity or the sender would turn it
// away, and only what is missing fetched over it.
func TestReconnectCarriesOn(t *testing.T) {
	for _, ephemeral := range []bool{false, true} {
		t.Run(map[bool]string{false: "kept identity", true: "ephemeral"}[ephemeral], func(t *testing.T) {
			isolate(t)
			src := filepath.Join(t.TempDir(), "film.bin")
			want := writeRand(t, src, 6<<20+123)
			invitation, sent, done := startShare(t, ShareOptions{
				Paths: []string{src}, Network: Network{RelayRegion: relayRegion(t)}, Recipients: 1,
			})

			ctx := t.Context()
			rec := newRecorder(t)
			em := newEmitter(rec.emit)
			d, err := knock(ctx, OpenOptions{Invitation: invitation, Ephemeral: ephemeral}, em)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.connect(ctx, dialTimeout, em)
			if err != nil {
				t.Fatal(err)
			}
			m := s.manifest
			c := &carrier{d: d, s: s, em: em, total: m.TotalSize}
			defer c.close()

			out := t.TempDir()
			runs := 0
			var from uint64 // where the second run started
			err = c.carry(ctx, func(s *opened) error {
				runs++
				first := true
				s.sc.SetProgress(func(_ string, done, _ uint64) {
					c.most = max(c.most, done)
					if runs == 2 && first {
						from = done
					}
					first = false
					if runs == 1 && done >= 3<<20 {
						s.cl.Close()
					}
				})
				if _, err := s.sc.Download(ctx, m, 0, out); err != nil {
					return err
				}
				return s.sc.Done()
			})
			if err != nil {
				t.Fatalf("carry: %v; saw %v", err, rec.kinds())
			}
			if runs != 2 || rec.count(isKind(EvReconnecting)) != 1 {
				t.Errorf("%d runs and %d reconnects, want 2 and 1", runs, rec.count(isKind(EvReconnecting)))
			}
			if from < 2<<20 {
				t.Errorf("the second connection started from byte %d, not from what was already here", from)
			}
			sameFile(t, filepath.Join(out, "film.bin"), want)
			c.close()
			waitShare(t, sent, done, ReasonComplete)
		})
	}
}

// TestSenderThatStoppedEndsIt is a sender who presses Ctrl-C halfway. The
// recipient must hear that it is over, soon, and as a kind of its own.
func TestSenderThatStoppedEndsIt(t *testing.T) {
	isolate(t)
	src := filepath.Join(t.TempDir(), "film.bin")
	writeRand(t, src, 200<<20)
	shareCtx, stop := context.WithCancel(t.Context())
	sent := newRecorder(t)
	ended := make(chan error, 1)
	go func() {
		ended <- Share(shareCtx, ShareOptions{
			Paths: []string{src}, Network: Network{RelayRegion: relayRegion(t)}, Recipients: 1,
			Expire: 2 * time.Minute, Emit: sent.emit,
		})
	}()
	invitation := sent.wait("invitation", isKind(EvInvitation)).Invitation

	rec := newRecorder(t)
	got := make(chan error, 1)
	go func() {
		got <- Receive(t.Context(), OpenOptions{Invitation: invitation, Emit: rec.emit}, acceptInto(t.TempDir()))
	}()
	rec.wait("progress", func(ev Event) bool { return ev.Event == EvProgress && ev.Done > 0 })
	stop()
	select {
	case err := <-got:
		if CodeOf(err) != CodeLost || !strings.Contains(Message(err), "What arrived is kept") {
			t.Errorf("Receive returned %v (code %q), want one of kind %q that says what is kept", err, CodeOf(err), CodeLost)
		}
	case <-time.After(40 * time.Second):
		t.Fatalf("the recipient was not told; saw %v", rec.kinds()[max(0, len(rec.kinds())-5):])
	}
	<-ended
}
