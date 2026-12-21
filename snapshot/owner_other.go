//go:build !unix

package snapshot

import "github.com/chenyiwen/p37/internal/remotesync"

func captureRepoOwner(string) *remotesync.MetaOwner { return nil }

func restoreRepoOwner(string, *remotesync.MetaOwner) error { return nil }
