//go:build !darwin && !linux

package seed

// cloneEntry copies src to dst recursively on platforms without native CoW file cloning.
func cloneEntry(src, dst string) error {
	return copyTree(src, dst, copyFileData)
}
