//go:build windows

package ledger

import "errors"

// lockExclusive refuses on Windows, where mutest does not run; see the scratch package's for why.
func lockExclusive(uintptr) error {
	return errors.New("mutest does not support Windows: it needs an advisory file lock to share the verdicts between sweeps")
}
