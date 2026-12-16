package cloudflare

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

// tokenFileMode: the volume holding the file is shared only with the
// connector, which runs as another uid and mounts it read-only, so the file
// is world-readable instead of being chowned (DockTail runs without
// CAP_CHOWN).
const tokenFileMode os.FileMode = 0o444

// tokenFileCurrent reports whether path holds exactly token with the
// expected mode.
func tokenFileCurrent(path, token string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != tokenFileMode {
		return false
	}
	b, err := os.ReadFile(path) //nolint:gosec // the path is DockTail's own configuration
	return err == nil && bytes.Equal(b, []byte(token))
}

// tokenFileDiffers reports a token file that holds another token.
func tokenFileDiffers(path, token string) bool {
	b, err := os.ReadFile(path) //nolint:gosec // the path is DockTail's own configuration
	return err == nil && len(b) > 0 && !bytes.Equal(b, []byte(token))
}

// writeTokenFile replaces path with token atomically: a temporary file in
// the same directory, then a rename. The existing file is never opened for
// writing: it is read-only, and without CAP_DAC_OVERRIDE not even root may
// write it.
func writeTokenFile(path, token string) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return fmt.Errorf("write tunnel token file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = tmp.WriteString(token); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write tunnel token file: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write tunnel token file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("write tunnel token file: %w", err)
	}
	if err = os.Chmod(tmpName, tokenFileMode); err != nil { //nolint:gosec // world-readable on purpose, see tokenFileMode
		return fmt.Errorf("write tunnel token file: %w", err)
	}
	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("write tunnel token file: %w", err)
	}
	return nil
}
