package syncengine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

// OpenFile is a version of a file that is read in pieces. Close it after use.
type OpenFile struct {
	Path  string
	Hash  string // SHA-256 of the contents
	Size  int64
	MTime int64 // in milliseconds

	file *os.File
}

func (f *OpenFile) Close() error { return f.file.Close() }

// Open returns what Read does, but does not hold the body in memory. The body was compared
// with its hash. The engine never changes a file in place, so a newer version does not
// change what CopyTo sends.
func (e *Engine) Open(path string) (*OpenFile, error) {
	var out *OpenFile
	err := e.withCopy(path, func(ent *entry, has localCopy) error {
		// Opening something else, such as a pipe, could wait forever.
		if err := e.mirror.regular(ent.path, has.side); err != nil {
			return err
		}
		root, name := e.mirror.locate(ent.path, has.side)
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		sum := sha256.New()
		size, err := io.Copy(sum, file)
		if err == nil && hex.EncodeToString(sum.Sum(nil)) != has.hash {
			err = ErrDamaged
		}
		if err == nil {
			_, err = file.Seek(0, io.SeekStart)
		}
		if err != nil {
			_ = file.Close()
			return err
		}
		out = &OpenFile{Path: ent.path, Hash: has.hash, Size: size, MTime: has.mtime, file: file}
		return nil
	})
	return out, err
}

// ReadHead calls read for a mirrored file, which reads as much of it as it needs. So the
// contents are not compared with their hash: like a search in FilesDir, this does not notice
// that something else changed them. An error of read means that the file cannot be read. It
// can then be called again, from the start. The errors are those of Read.
func (e *Engine) ReadHead(path string, read func(io.Reader) error) error {
	return e.withCopy(path, func(ent *entry, has localCopy) error {
		if err := e.mirror.regular(ent.path, has.side); err != nil {
			return err
		}
		root, name := e.mirror.locate(ent.path, has.side)
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		return read(file)
	})
}

// CheckCopy returns the error of Open without reading the file, so it does not notice that
// something else changed the contents.
func (e *Engine) CheckCopy(path string) error {
	return e.withCopy(path, func(ent *entry, has localCopy) error {
		return e.mirror.regular(ent.path, has.side)
	})
}

func (m *mirror) regular(vaultPath string, side bool) error {
	info, err := m.stat(vaultPath, side)
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("not a regular file: %s", info.Mode())
	}
	return err
}

// CopyTo writes the body to w, once. If something else has changed the file since Open, it
// returns ErrDamaged before it has written the last piece, so that w never gets a complete
// body of Size bytes that is not the announced version.
func (f *OpenFile) CopyTo(w io.Writer) error {
	sum := sha256.New()
	buffer := make([]byte, 64<<10)
	for left := f.Size; ; {
		piece := buffer[:min(left, int64(len(buffer)))]
		_, err := io.ReadFull(f.file, piece)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return ErrDamaged // it is shorter now
		}
		if err != nil {
			return err
		}
		sum.Write(piece)
		left -= int64(len(piece))
		if left == 0 && hex.EncodeToString(sum.Sum(nil)) != f.Hash {
			return ErrDamaged
		}
		if _, err := w.Write(piece); err != nil {
			return err
		}
		if left == 0 {
			return nil
		}
	}
}
