package magpie

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

// Protect the approval, rollback slot and version pins together. This prevents
// editing an installation lock from choosing a different reviewed release.
// The key and the lock require OS protection; Bun is not a sandbox.
func (p *storePolicy) stateSeal(state *storeState, create bool) (string, error) {
	path := filepath.Join(p.Root, ".approval-key")
	var key [32]byte
	info, err := os.Lstat(path)
	if create && errors.Is(err, os.ErrNotExist) {
		// Apply owns the store's single writer lock. Never replace an existing
		// or missing verification key when reading committed state.
		rand.Read(key[:])
		if err := misc.WriteFileAtomic(path, key[:], 0600); err != nil {
			return "", errStoreUnavailable
		}
	} else {
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(key)) || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
			return "", errStoreUnavailable
		}
		f, errOpen := os.OpenFile(path, sourceFlags, 0)
		if errOpen != nil {
			return "", errStoreUnavailable
		}
		defer closeSource(f)
		opened, errStat := f.Stat()
		if errStat != nil || !sameSource(info, opened) || !validPackageEntry(f, opened) {
			return "", errStoreUnavailable
		}
		if _, errRead := io.ReadFull(f, key[:]); errRead != nil || !unchanged(path, info) {
			return "", errStoreUnavailable
		}
	}
	// storeIdentity uses stable map ordering and ignores the seal itself.
	digest := storeIdentity(state)
	if digest == "" {
		return "", errStoreUnavailable
	}
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte(digest))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func (p *storePolicy) verifySeal(state *storeState) bool {
	if state.Seal == "" {
		// Pre-managed strict locks are still valid, but they cannot introduce
		// a managed approval, even by deleting the seal field.
		for _, inst := range state.Installations {
			if inst.Current.Authorization != nil || inst.Previous != nil && inst.Previous.Authorization != nil {
				return false
			}
		}
		return true
	}
	want, err := p.stateSeal(state, false)
	return err == nil && hmac.Equal([]byte(state.Seal), []byte(want))
}
