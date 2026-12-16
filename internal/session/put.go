package session

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// servePut handles receive mode: PUT_BEGIN, a run of PUT_DATA, then PUT_END.
// It reports whether a file was received.
//
// Receive mode has no manifest and therefore no chunk hashes, because the
// sender is the client and it announces each file as it starts. The size in
// PUT_BEGIN is what bounds the write; a stream that stops short is reported
// as a failure and the partial file is discarded rather than published.
//
// The announced name may be a relative path. Its directories are created
// under OutDir, and the file is written to a temporary name in its final
// directory, so the rename that publishes it never crosses a filesystem.
func (s *Server) servePut(peer transport.PeerID, r *wire.Reader, w *wire.Writer, t wire.Type, p []byte) (bool, error) {
	if s.cfg.Manifest.Mode != wire.ModeReceive {
		return false, writeErr(w, "this session does not accept files")
	}
	if t != wire.TypePutBegin {
		// PUT_DATA and PUT_END are only meaningful inside a PUT that
		// PUT_BEGIN opened, and that run is consumed below, so reaching here
		// means the client sent them out of order.
		return false, fmt.Errorf("%w: %v outside a PUT", wire.ErrProtocol, t)
	}

	pb, err := wire.DecodePutBegin(p)
	if err != nil {
		return false, err
	}
	name, err := dropfs.SafePath(pb.Name)
	if err != nil {
		s.cfg.Logf("rejecting upload: %v", err)
		return false, writeErr(w, "unacceptable filename")
	}
	dest, err := dropfs.MkdirParents(s.cfg.OutDir, name)
	if err != nil {
		s.cfg.Logf("rejecting upload of %q: %v", name, err)
		return false, writeErr(w, "cannot write here")
	}

	tmp, err := os.CreateTemp(filepath.Dir(dest), tempPattern(filepath.Base(dest)))
	if err != nil {
		s.cfg.Logf("creating temp file for %q: %v", name, err)
		return false, writeErr(w, "cannot write here")
	}
	tmpPath := tmp.Name()
	// Until the transfer completes and the file is renamed into place, both
	// of these clean up. After a successful Rename they are no-ops.
	defer tmp.Close()
	defer os.Remove(tmpPath)

	s.emit(ServerEvent{Kind: PeerProgress, Peer: peer, File: name, Total: pb.Size})

	var written uint64
	for {
		ft, fp, err := r.ReadFrame()
		if err != nil {
			if errors.Is(err, io.EOF) {
				// The stream ended on a frame boundary, but in the middle
				// of a file. To the caller a bare EOF is a client that
				// finished and left; this one did not finish.
				err = io.ErrUnexpectedEOF
			}
			return false, err
		}
		switch ft {
		case wire.TypePutData:
			if written+uint64(len(fp)) > pb.Size {
				// A sender that overruns its own declaration is either broken
				// or trying to fill the disk. Neither gets more bytes.
				s.cfg.Logf("upload of %q overran its declared size of %d bytes", name, pb.Size)
				return false, writeErr(w, "upload exceeded its declared size")
			}
			if _, err := tmp.Write(fp); err != nil {
				s.cfg.Logf("writing %s: %v", tmpPath, err)
				return false, writeErr(w, "write failed")
			}
			written += uint64(len(fp))
			s.emit(ServerEvent{Kind: PeerProgress, Peer: peer, File: name, Done: written, Total: pb.Size})
		case wire.TypePutEnd:
			if written != pb.Size {
				s.cfg.Logf("upload of %q ended at %d of %d bytes", name, written, pb.Size)
				return false, writeErr(w, "upload ended early")
			}
			if err := tmp.Sync(); err != nil {
				return false, writeErr(w, "write failed")
			}
			if err := tmp.Close(); err != nil {
				return false, writeErr(w, "write failed")
			}
			final, err := s.place(tmpPath, name)
			if err != nil {
				s.cfg.Logf("%v", err)
				return false, writeErr(w, "cannot write here")
			}
			if err := os.Chmod(final, 0o600); err != nil {
				s.cfg.Logf("chmod %s: %v", final, err)
			}
			s.emit(ServerEvent{Kind: Received, Peer: peer, File: name, Path: final, Total: pb.Size})
			return true, w.WriteFrame(wire.TypeOK, nil)
		default:
			return false, fmt.Errorf("%w: %v inside a PUT", wire.ErrProtocol, ft)
		}
	}
}

// place renames a finished upload to a free path for name under OutDir and
// returns that path. It never overwrites: the name comes from the peer.
func (s *Server) place(tmpPath, name string) (string, error) {
	s.placeMu.Lock()
	defer s.placeMu.Unlock()
	final, err := dropfs.UniquePath(s.cfg.OutDir, name)
	if err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, final); err != nil {
		return "", fmt.Errorf("session: renaming %s: %w", tmpPath, err)
	}
	return final, nil
}

// tempPattern is the os.CreateTemp pattern for an upload that will become
// base: hidden, and recognisably that file, but cut short enough that the
// random part and suffix CreateTemp adds still fit in one 255-byte name.
func tempPattern(base string) string {
	const keep = 200
	if len(base) > keep {
		base = base[:keep]
		for !utf8.ValidString(base) {
			base = base[:len(base)-1]
		}
	}
	return "." + base + ".*" + dropfs.PartSuffix
}
