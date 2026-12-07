//go:build linux

package sites

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	xfsMagic              = 0x58465342
	xfsGetQuota           = (('X'<<8)|3)<<8 | 2
	xfsSetLimit           = (('X'<<8)|4)<<8 | 2
	xfsGetStatus          = (('X'<<8)|8)<<8 | 2
	xfsGetNext            = (('X'<<8)|9)<<8 | 2
	xfsProjectAccounting  = 1 << 4
	xfsProjectEnforcement = 1 << 5
	xfsProjectQuota       = 1 << 1
	xfsHardLimit          = 1 << 3
	xfsProjectInherit     = 1 << 9
	fsGetXattr            = 0x801c581f
	fsSetXattr            = 0x401c5820
)

type xfsDiskQuota struct {
	Version     int8
	Flags       int8
	FieldMask   uint16
	ID          uint32
	BlockHard   uint64
	BlockSoft   uint64
	InodeHard   uint64
	InodeSoft   uint64
	Blocks      uint64
	Inodes      uint64
	ITimer      int32
	BTimer      int32
	IWarns      uint16
	BWarns      uint16
	TimerHigh   [4]int8
	RTBlockHard uint64
	RTBlockSoft uint64
	RTBlocks    uint64
	RTTimer     int32
	RTWarns     uint16
	Padding3    int16
	Padding4    [8]byte
}

type xfsAttr struct {
	Flags      uint32
	ExtSize    uint32
	Extents    uint32
	Project    uint32
	CowExtSize uint32
	Padding    [8]byte
}

type xfsQuotaBackend struct {
	fd         int
	root       string
	start, end uint32
}

func configureDiskQuota(root string) (quotaBackend, int64, error) {
	enabled := os.Getenv("AERIS_XFS_QUOTAS")
	if enabled == "" || enabled == "false" {
		return nil, 0, nil
	}
	if enabled != "true" || os.Geteuid() != 0 {
		return nil, 0, errors.New("XFS quotas require AERIS_XFS_QUOTAS=true and a privileged root worker")
	}
	start, e1 := strconv.ParseUint(os.Getenv("AERIS_XFS_PROJECT_START"), 10, 32)
	end, e2 := strconv.ParseUint(os.Getenv("AERIS_XFS_PROJECT_END"), 10, 32)
	budget, e3 := strconv.ParseInt(os.Getenv("AERIS_HOST_DISK_MB"), 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || start == 0 || end < start || end-start > 65535 || budget <= 0 {
		return nil, 0, errors.New("set a positive disk budget and an exclusive XFS project ID range of at most 65536 IDs")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(root, &fs); err != nil || fs.Type != xfsMagic {
		return nil, 0, errors.New("worker data directory must reside on an XFS filesystem")
	}
	totalMB := int64(fs.Blocks) * int64(fs.Bsize) / (1024 * 1024)
	overhead := totalMB / 10
	if overhead < 1024 {
		overhead = 1024
	}
	if budget > totalMB-overhead {
		return nil, 0, errors.New("disk budget exceeds filesystem size after reserved overhead")
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("open XFS worker root: %w", err)
	}
	q := &xfsQuotaBackend{fd: fd, root: root, start: uint32(start), end: uint32(end)}
	if err := q.checkEnabled(); err != nil {
		_ = q.close()
		return nil, 0, err
	}
	return q, budget, nil
}

func (q *xfsQuotaBackend) control(command uintptr, id uint32, pointer unsafe.Pointer) error {
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(q.fd), command, uintptr(id), uintptr(pointer), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func (q *xfsQuotaBackend) checkEnabled() error {
	var status [256]byte
	status[0] = 1
	if err := q.control(xfsGetStatus, 0, unsafe.Pointer(&status[0])); err != nil {
		return fmt.Errorf("inspect XFS quota state (Linux 5.14+ and CAP_SYS_ADMIN required): %w", err)
	}
	flags := binary.NativeEndian.Uint16(status[2:4])
	if flags&(xfsProjectAccounting|xfsProjectEnforcement) != xfsProjectAccounting|xfsProjectEnforcement {
		return errors.New("XFS project quota accounting and enforcement must both be enabled")
	}
	return nil
}

func (q *xfsQuotaBackend) nextID(reserved map[uint32]bool) (uint32, error) {
	if err := q.checkEnabled(); err != nil {
		return 0, err
	}
	return unusedProjectID(q.start, q.end, reserved, func(id uint32) (bool, error) {
		var existing xfsDiskQuota
		err := q.control(xfsGetNext, id, unsafe.Pointer(&existing))
		if errors.Is(err, unix.ESRCH) || err == nil && existing.ID > id {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("inspect XFS project ID: %w", err)
		}
		return true, nil
	})
}

func unusedProjectID(start, end uint32, reserved map[uint32]bool, occupied func(uint32) (bool, error)) (uint32, error) {
	for candidate := uint64(start); candidate <= uint64(end); candidate++ {
		id := uint32(candidate)
		if reserved[id] {
			continue
		}
		inUse, err := occupied(id)
		if err != nil {
			return 0, err
		}
		if !inUse {
			return id, nil
		}
	}
	return 0, errors.New("no unused XFS project ID remains in the configured range")
}

func (q *xfsQuotaBackend) limit(id uint32, megabytes int64) error {
	if megabytes < 0 || megabytes > 1048576 {
		return errors.New("invalid XFS quota limit")
	}
	value := xfsDiskQuota{Version: 1, Flags: xfsProjectQuota, FieldMask: xfsHardLimit, ID: id, BlockHard: uint64(megabytes) * 2048}
	if err := q.control(xfsSetLimit, id, unsafe.Pointer(&value)); err != nil {
		return fmt.Errorf("set XFS project quota: %w", err)
	}
	return nil
}

func (q *xfsQuotaBackend) get(id uint32) (xfsDiskQuota, error) {
	var value xfsDiskQuota
	err := q.control(xfsGetQuota, id, unsafe.Pointer(&value))
	return value, err
}

func (q *xfsQuotaBackend) attr(path string, id uint32, set bool) error {
	if !strings.HasPrefix(path, q.root+string(filepath.Separator)) {
		return errors.New("quota directory is outside worker data")
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var rootStat, dirStat unix.Stat_t
	if unix.Fstat(q.fd, &rootStat) != nil || unix.Fstat(fd, &dirStat) != nil || rootStat.Dev != dirStat.Dev {
		return errors.New("quota directories must be on the worker XFS filesystem")
	}
	var attr xfsAttr
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsGetXattr, uintptr(unsafe.Pointer(&attr)))
	if errno != 0 {
		return errno
	}
	if set {
		entries, err := os.ReadDir(path)
		if err != nil || len(entries) != 0 || attr.Project != 0 || attr.Flags&xfsProjectInherit != 0 {
			return errors.New("quota directory must be empty and not owned by another project")
		}
		attr.Project = id
		attr.Flags |= xfsProjectInherit
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsSetXattr, uintptr(unsafe.Pointer(&attr)))
		if errno != 0 {
			return errno
		}
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsGetXattr, uintptr(unsafe.Pointer(&attr)))
		if errno != 0 {
			return errno
		}
	}
	if attr.Project != id || attr.Flags&xfsProjectInherit == 0 {
		return errors.New("XFS project inheritance is not active")
	}
	return nil
}

func (q *xfsQuotaBackend) prepare(id uint32, limit int64, directories []string) error {
	if err := q.checkEnabled(); err != nil {
		return err
	}
	if err := q.limit(id, limit); err != nil {
		return err
	}
	for _, directory := range directories {
		if err := q.attr(directory, id, true); err != nil {
			return err
		}
	}
	return q.verify(id, limit, directories)
}

func (q *xfsQuotaBackend) assignDirectory(id uint32, directory string) error {
	if err := q.checkEnabled(); err != nil {
		return err
	}
	return q.attr(directory, id, true)
}

func (q *xfsQuotaBackend) verify(id uint32, limit int64, directories []string) error {
	if err := q.checkEnabled(); err != nil {
		return err
	}
	value, err := q.get(id)
	if err != nil || value.ID != id || value.BlockHard != uint64(limit)*2048 {
		return errors.New("XFS project hard limit could not be verified")
	}
	for _, directory := range directories {
		if err := q.attr(directory, id, false); err != nil {
			return err
		}
	}
	return nil
}

func (q *xfsQuotaBackend) resize(id uint32, oldLimit, newLimit int64, directories []string) error {
	if err := q.verify(id, oldLimit, directories); err != nil {
		return err
	}
	if err := q.limit(id, newLimit); err != nil {
		return err
	}
	return q.verify(id, newLimit, directories)
}

func (q *xfsQuotaBackend) clear(id uint32, limit int64) error {
	if err := q.checkEnabled(); err != nil {
		return err
	}
	value, err := q.get(id)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil || value.ID != id || value.Blocks != 0 || value.Inodes != 0 {
		return errors.New("XFS project quota cannot be cleared while ownership or usage is uncertain")
	}
	if value.BlockHard == 0 {
		return nil
	}
	if value.BlockHard != uint64(limit)*2048 {
		return errors.New("XFS project limit changed unexpectedly")
	}
	return q.limit(id, 0)
}

func (q *xfsQuotaBackend) close() error { return unix.Close(q.fd) }
