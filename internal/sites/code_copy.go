package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"golang.org/x/sys/unix"
)

const maxCodeBytes = 512 << 20
const maxCodeEntries = 50000

// envExample is the committed, secret-free environment template apps such as
// Laravel ship with their code; every other .env* file may hold secrets.
const envExample = ".env.example"

// codeCopy tracks one bounded copy of an app's code directory.
type codeCopy struct {
	// excludes lists the app's CodeExcludes.
	excludes []string
	entries  int
	size     int64
}

// excluded reports whether the entry at relative path (slash-separated, from
// the copied root) is skipped.
func (c *codeCopy) excluded(relative string) bool {
	name := path.Base(relative)
	if name == ".git" || (strings.HasPrefix(name, ".env") && name != envExample) {
		return true
	}
	for _, exclude := range c.excludes {
		if anchored, ok := strings.CutPrefix(exclude, "/"); ok {
			if relative == anchored {
				return true
			}
		} else if name == exclude {
			return true
		}
	}
	return false
}

// copyCode copies the app's code directory from the source site to
// destination, reading only real files and never following symlinks.
func (m *Manager) copyCode(ctx context.Context, application, source, theme, destination string) error {
	definition, ok := apps.Lookup(application)
	if !ok {
		return fmt.Errorf("%w: unknown application %s", ErrInvalid, application)
	}
	fd, err := unix.Open(filepath.Join(m.root, source), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), source)
	defer dir.Close()
	components := []string{"files"}
	if code := definition.CodePath(theme); code != "" {
		components = append(components, strings.Split(code, "/")...)
	}
	for _, name := range components {
		next, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return fmt.Errorf("open source code directory: %w", err)
		}
		if err := dir.Close(); err != nil {
			unix.Close(next)
			return err
		}
		dir = os.NewFile(uintptr(next), name)
	}
	defer dir.Close()
	if err := os.Mkdir(destination, 0755); err != nil {
		return err
	}
	copier := codeCopy{excludes: definition.CodeExcludes}
	return copier.directory(ctx, dir, destination, "")
}

// directory copies source into destination; relative is source's
// slash-separated path from the copied root.
func (c *codeCopy) directory(ctx context.Context, source *os.File, destination, relative string) error {
	before, err := source.Stat()
	if err != nil {
		return err
	}
	for {
		list, readErr := source.ReadDir(128)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		for _, entry := range list {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			entryPath := path.Join(relative, name)
			if c.excluded(entryPath) {
				continue
			}
			c.entries++
			if c.entries > maxCodeEntries {
				return errors.New("source code has too many entries")
			}
			if entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			fd, err := unix.Openat(int(source.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
			if err != nil {
				return fmt.Errorf("open source code entry: %w", err)
			}
			file := os.NewFile(uintptr(fd), name)
			info, err := file.Stat()
			if err != nil {
				file.Close()
				return err
			}
			target := filepath.Join(destination, name)
			switch {
			case info.IsDir():
				err = os.Mkdir(target, 0755)
				if err == nil {
					err = c.directory(ctx, file, target, entryPath)
				}
			case info.Mode().IsRegular():
				if info.Size() > maxCodeBytes-c.size {
					err = errors.New("source code exceeds size limit")
					break
				}
				c.size += info.Size()
				mode := os.FileMode(0644)
				if info.Mode()&0111 != 0 {
					mode = 0755
				}
				var output *os.File
				output, err = os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
				if err == nil {
					var copied int64
					copied, err = io.Copy(output, &contextReader{ctx: ctx, reader: io.LimitReader(file, info.Size()+1)})
					if err == nil && copied != info.Size() {
						err = errors.New("source code changed during copy")
					}
					if err == nil {
						after, statErr := file.Stat()
						if statErr != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
							err = errors.Join(errors.New("source code changed during copy"), statErr)
						}
					}
					err = errors.Join(err, output.Close())
				}
			default:
				err = errors.New("source code contains an unsupported file")
			}
			err = errors.Join(err, file.Close())
			if err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	after, err := source.Stat()
	if err != nil || !before.ModTime().Equal(after.ModTime()) {
		return errors.Join(errors.New("source code directory changed during copy"), err)
	}
	return nil
}
