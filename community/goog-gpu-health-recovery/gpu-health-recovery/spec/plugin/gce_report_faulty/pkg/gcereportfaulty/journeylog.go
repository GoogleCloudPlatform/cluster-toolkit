// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gcereportfaulty

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// tarballSuffix is appended to the journey log directory to name its tarball.
const tarballSuffix = ".tar.gz"

// packageJourneyLog archives the contents of the journey log directory dir,
// an absolute path, into the sibling file <dir>.tar.gz and returns the path
// of that file, which is dir without trailing slashes plus tarballSuffix.
//
// The tarball holds the regular files and directories of dir, byte for byte,
// under one top-level directory named after dir. Anything else in dir is
// skipped with a warning that names it. The tarball is written to a temporary
// file next to it and renamed into place, so an existing tarball is replaced
// only by a complete one, and it is never deleted.
//
// No symbolic link is followed at dir or below it: dir itself must be a
// directory, not a link to one, and must not have a ".." segment.
//
// An error starts with `reading journey log dir "<dir>": ` when dir, or a
// file or directory in it, cannot be read, and with "writing journey log
// tarball: " when the tarball cannot be written.
func packageJourneyLog(dir string, warnf func(format string, args ...any)) (string, error) {
	root, base, err := validateJourneyLogDir(dir)
	if err != nil {
		return "", err
	}
	// Read root before creating a temporary file next to it, so an unreadable
	// journey_log_dir fails as a read error even when its parent directory is
	// unwritable and leaves the parent untouched.
	info, entries, err := readDirNoFollow(root)
	if err != nil {
		return "", readError(dir, err)
	}
	return writeJourneyLogTarball(dir, root, base, info, entries, warnf)
}

// validateJourneyLogDir validates that dir names a real directory (not a
// symlink and with no ".." segment) and returns the trimmed path and its base
// name.
func validateJourneyLogDir(dir string) (root, base string, err error) {
	root = strings.TrimRight(dir, "/")
	base = filepath.Base(root)
	if root == "" || base == "." || base == ".." {
		// The directory has no name to give to the tarball and to its
		// top-level directory.
		return "", "", readError(dir, errors.New("the path does not end in a directory name"))
	}
	for _, segment := range strings.Split(root, "/") {
		if segment == ".." {
			return "", "", readError(dir, errors.New(`the path has a ".." segment`))
		}
	}
	// Lstat, so that a symbolic link to a directory is not taken for one.
	linkInfo, err := os.Lstat(root)
	if err != nil {
		return "", "", readError(dir, err)
	}
	if linkInfo.Mode()&fs.ModeSymlink != 0 {
		return "", "", readError(dir, errors.New("a symbolic link, not a directory"))
	}
	if !linkInfo.IsDir() {
		return "", "", readError(dir, errors.New("not a directory"))
	}
	return root, base, nil
}

// writeJourneyLogTarball writes root and its entries into a temporary file
// next to root, syncs and closes it, and renames it to <root>.tar.gz.
func writeJourneyLogTarball(dir, root, base string, info fs.FileInfo, entries []fs.DirEntry, warnf func(format string, args ...any)) (string, error) {
	tarball := root + tarballSuffix
	tmp, err := os.CreateTemp(filepath.Dir(root), "."+base+tarballSuffix+".tmp-*")
	if err != nil {
		return "", writeError(err)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	a := &archiver{dir: dir, warnf: warnf}
	if err := a.writeTo(tmp, root, base, info, entries); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", writeError(err)
	}
	if err := tmp.Close(); err != nil {
		return "", writeError(err)
	}
	if err := os.Rename(tmp.Name(), tarball); err != nil {
		return "", writeError(err)
	}
	renamed = true
	return tarball, nil
}

// readError wraps an error of reading the journey log directory dir.
func readError(dir string, err error) error {
	return fmt.Errorf("reading journey log dir %q: %w", dir, err)
}

// writeError wraps an error of writing the tarball.
func writeError(err error) error {
	return fmt.Errorf("writing journey log tarball: %w", err)
}

// archiver writes one journey log directory to a tar stream.
type archiver struct {
	// dir is the journey log directory as the request names it, for errors.
	dir   string
	warnf func(format string, args ...any)
	tw    *tar.Writer
}

// writeTo writes the directory root, whose FileInfo is info and entries are
// entries, to w as a gzip-compressed tar stream with the single top-level
// directory name.
func (a *archiver) writeTo(w io.Writer, root, name string, info fs.FileInfo, entries []fs.DirEntry) error {
	// The gzip header is left empty (no name, no time), so that it does not
	// depend on when the plugin ran.
	zw := gzip.NewWriter(w)
	a.tw = tar.NewWriter(zw)
	if err := a.addDirEntries(root, name, info, entries); err != nil {
		return err
	}
	if err := a.tw.Close(); err != nil {
		return writeError(err)
	}
	if err := zw.Close(); err != nil {
		return writeError(err)
	}
	return nil
}

// readDirNoFollow returns the FileInfo of the directory at path and its
// entries in file name order.
//
// The directory can be replaced between the Lstat that found it and this
// call. As in addFile, O_NOFOLLOW keeps a symbolic link at path from being
// followed and O_NONBLOCK keeps a FIFO from blocking the open; O_DIRECTORY
// makes the open fail for anything that is not a directory. The FileInfo and
// the entries both come from the open directory.
func readDirNoFollow(path string) (fs.FileInfo, []fs.DirEntry, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return info, entries, nil
}

// addDir adds the directory at path, with all it holds, to the archive as
// name. A directory that was replaced by something else since it was listed
// is an error.
func (a *archiver) addDir(path, name string) error {
	info, entries, err := readDirNoFollow(path)
	if err != nil {
		return readError(a.dir, err)
	}
	return a.addDirEntries(path, name, info, entries)
}

// addDirEntries adds the directory at path, with its already-read entries, to
// the archive as name. Entries are added in the order given.
func (a *archiver) addDirEntries(path, name string, info fs.FileInfo, entries []fs.DirEntry) error {
	header := &tar.Header{
		Typeflag: tar.TypeDir,
		Name:     name + "/",
		Mode:     int64(info.Mode().Perm()),
		ModTime:  info.ModTime(),
	}
	if err := a.tw.WriteHeader(header); err != nil {
		return writeError(err)
	}
	for _, entry := range entries {
		entryPath := filepath.Join(path, entry.Name())
		entryName := name + "/" + entry.Name()
		// Lstat, so that a symbolic link is seen as one and never followed.
		entryInfo, err := os.Lstat(entryPath)
		if err != nil {
			return readError(a.dir, err)
		}
		switch {
		case entryInfo.IsDir():
			err = a.addDir(entryPath, entryName)
		case entryInfo.Mode().IsRegular():
			err = a.addFile(entryPath, entryName)
		default:
			a.skip(entryPath, entryInfo.Mode())
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// addFile adds the regular file at path to the archive as name.
func (a *archiver) addFile(path, name string) error {
	// The file can be replaced between Lstat and open. O_NOFOLLOW keeps a
	// symbolic link from being followed and O_NONBLOCK keeps a FIFO from
	// blocking the open; the type is then checked again on the open file.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		a.skip(path, fs.ModeSymlink)
		return nil
	}
	if err != nil {
		return readError(a.dir, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return readError(a.dir, err)
	}
	if !info.Mode().IsRegular() {
		a.skip(path, info.Mode())
		return nil
	}

	header := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     int64(info.Mode().Perm()),
		Size:     info.Size(),
		ModTime:  info.ModTime(),
	}
	if err := a.tw.WriteHeader(header); err != nil {
		return writeError(err)
	}
	// The archive entry holds exactly the size announced in its header: a
	// file that grows while it is read is archived up to that size, and one
	// that shrinks is an error.
	src := &readErrorRecorder{r: f}
	_, err = io.CopyN(a.tw, src, info.Size())
	switch {
	case src.err != nil:
		return readError(a.dir, src.err)
	case errors.Is(err, io.EOF):
		return readError(a.dir, fmt.Errorf("%s: the file shrank while it was read", path))
	case err != nil:
		return writeError(err)
	}
	return nil
}

// skip warns that the entry at path is left out of the archive.
func (a *archiver) skip(path string, mode fs.FileMode) {
	a.warnf("journey log: skipping %q: not a regular file or directory (%s)", path, mode.Type())
}

// readErrorRecorder is a reader that records the first error of r other than
// io.EOF, which tells a failed read from a failed write after a copy.
type readErrorRecorder struct {
	r   io.Reader
	err error
}

// Read implements io.Reader.
func (r *readErrorRecorder) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}
