package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const maxThemeBytes = 512 << 20
const maxThemeEntries = 50000

// copyTheme reads only real files below the source theme, never following symlinks.
func (m *Manager) copyTheme(ctx context.Context, source, theme, destination string) error {
	fd, err := unix.Open(filepath.Join(m.root, source), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), source)
	defer dir.Close()
	for _, name := range []string{"files", "public", "wp-content", "themes", theme} {
		next, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return fmt.Errorf("open source theme directory: %w", err)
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
	var entries int
	var size int64
	return copyThemeDirectory(ctx, dir, destination, &entries, &size)
}

func copyThemeDirectory(ctx context.Context, source *os.File, destination string, entries *int, size *int64) error {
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
			if name == ".git" || strings.HasPrefix(name, ".env") || name == ".meros-sync" {
				continue
			}
			*entries++
			if *entries > maxThemeEntries {
				return errors.New("source theme has too many entries")
			}
			if entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			fd, err := unix.Openat(int(source.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
			if err != nil {
				return fmt.Errorf("open source theme entry: %w", err)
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
					err = copyThemeDirectory(ctx, file, target, entries, size)
				}
			case info.Mode().IsRegular():
				if info.Size() > maxThemeBytes-*size {
					err = errors.New("source theme exceeds size limit")
					break
				}
				*size += info.Size()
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
						err = errors.New("source theme changed during copy")
					}
					if err == nil {
						after, statErr := file.Stat()
						if statErr != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
							err = errors.Join(errors.New("source theme changed during copy"), statErr)
						}
					}
					err = errors.Join(err, output.Close())
				}
			default:
				err = errors.New("source theme contains an unsupported file")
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
		return errors.Join(errors.New("source theme directory changed during copy"), err)
	}
	return nil
}
