//go:build unix

package snapshot

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/chenyiwen/p37/internal/remotesync"
)

func captureRepoOwner(root string) *remotesync.MetaOwner {
	fi, err := os.Stat(filepath.Join(root, ".p37"))
	if err != nil {
		fi, err = os.Stat(root)
		if err != nil {
			return nil
		}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return &remotesync.MetaOwner{UID: int(st.Uid), GID: int(st.Gid)}
}

func restoreRepoOwner(root string, owner *remotesync.MetaOwner) error {
	if owner == nil || os.Geteuid() != 0 {
		return nil
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := os.Lchown(p, owner.UID, owner.GID); err != nil {
			if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) {
				return nil
			}
			return err
		}
		return nil
	})
}
