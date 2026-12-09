package appdirs

import "os"

// EnsurePrivateDir creates dir and its missing parents, then sets dir itself
// to PrivateDirPerm. The chmod repairs a directory that already existed with
// looser permissions, which MkdirAll leaves alone. A symlink at dir is
// followed; a caller that must refuse one checks with os.Lstat first.
func EnsurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, PrivateDirPerm); err != nil {
		return err
	}
	return os.Chmod(dir, PrivateDirPerm)
}

// ChmodSensitiveFile sets the regular file at path to SensitiveFilePerm. A
// symlink or any other non-regular entry is left unchanged, so a link planted
// at path cannot redirect the mode change. A missing path is an error.
func ChmodSensitiveFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	return os.Chmod(path, SensitiveFilePerm)
}
