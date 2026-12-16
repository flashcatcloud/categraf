//go:build !no_logs

package file

// fileIDAt returns the identity of the file currently at path, or an empty
// string when it cannot be opened or identified.
func fileIDAt(path string) string {
	f, err := openFile(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	return fileIDOf(f)
}
