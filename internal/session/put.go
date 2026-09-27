package session

import (
	"fmt"
	"os"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// servePut handles receive mode: PUT_BEGIN, a run of PUT_DATA, then PUT_END.
//
// Receive mode has no manifest and therefore no chunk hashes, because the
// sender is the client and it announces each file as it starts. The size in
// PUT_BEGIN is what bounds the write; a stream that stops short is reported
// as a failure and the partial file is discarded rather than published.
func (s *Server) servePut(r *wire.Reader, w *wire.Writer, t wire.Type, p []byte) error {
	if s.cfg.Manifest.Mode != wire.ModeReceive {
		return writeErr(w, "this session does not accept files")
	}
	if t != wire.TypePutBegin {
		// PUT_DATA and PUT_END are only meaningful inside a PUT that
		// PUT_BEGIN opened, and that run is consumed below, so reaching here
		// means the client sent them out of order.
		return fmt.Errorf("%w: %v outside a PUT", wire.ErrProtocol, t)
	}

	pb, err := wire.DecodePutBegin(p)
	if err != nil {
		return err
	}
	name, err := dropfs.SafeName(pb.Name)
	if err != nil {
		s.cfg.Logf("rejecting upload: %v", err)
		return writeErr(w, "unacceptable filename")
	}

	tmp, err := os.CreateTemp(s.cfg.OutDir, "."+name+".*"+dropfs.PartSuffix)
	if err != nil {
		s.cfg.Logf("creating temp file in %s: %v", s.cfg.OutDir, err)
		return writeErr(w, "cannot write here")
	}
	tmpPath := tmp.Name()
	// Until the transfer completes and the file is renamed into place, both
	// of these clean up. After a successful Rename they are no-ops.
	defer tmp.Close()
	defer os.Remove(tmpPath)

	s.cfg.Logf("receiving %q (%s)", name, humanBytes(pb.Size))

	var written uint64
	for {
		ft, fp, err := r.ReadFrame()
		if err != nil {
			return err
		}
		switch ft {
		case wire.TypePutData:
			if written+uint64(len(fp)) > pb.Size {
				// A sender that overruns its own declaration is either broken
				// or trying to fill the disk. Neither gets more bytes.
				s.cfg.Logf("upload of %q overran its declared size of %d bytes", name, pb.Size)
				return writeErr(w, "upload exceeded its declared size")
			}
			if _, err := tmp.Write(fp); err != nil {
				s.cfg.Logf("writing %s: %v", tmpPath, err)
				return writeErr(w, "write failed")
			}
			written += uint64(len(fp))
		case wire.TypePutEnd:
			if written != pb.Size {
				s.cfg.Logf("upload of %q ended at %d of %d bytes", name, written, pb.Size)
				return writeErr(w, "upload ended early")
			}
			if err := tmp.Sync(); err != nil {
				return writeErr(w, "write failed")
			}
			if err := tmp.Close(); err != nil {
				return writeErr(w, "write failed")
			}
			final, err := dropfs.UniquePath(s.cfg.OutDir, name)
			if err != nil {
				s.cfg.Logf("%v", err)
				return writeErr(w, "cannot write here")
			}
			if err := os.Rename(tmpPath, final); err != nil {
				s.cfg.Logf("renaming %s: %v", tmpPath, err)
				return writeErr(w, "write failed")
			}
			if err := os.Chmod(final, 0o600); err != nil {
				s.cfg.Logf("chmod %s: %v", final, err)
			}
			s.cfg.Logf("received %q -> %s", name, final)
			s.noteReceived(name)
			return w.WriteFrame(wire.TypeOK, nil)
		default:
			return fmt.Errorf("%w: %v inside a PUT", wire.ErrProtocol, ft)
		}
	}
}

// noteReceived records a completed upload and fires OnComplete for the first
// one, which is what lets a one-shot receiver exit on its own.
func (s *Server) noteReceived(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received[name] = true
	if s.done {
		return
	}
	s.done = true
	if s.cfg.OnComplete != nil {
		go s.cfg.OnComplete()
	}
}
