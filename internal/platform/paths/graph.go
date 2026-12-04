package paths

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
)

// GraphRepoDir gives linked checkouts a shared repository namespace without creating it.
func GraphRepoDir(stateDir, repoRoot string) (string, error) {
	common, err := GitCommonDir(repoRoot)
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "graph", pathHash(common)), nil
}

// GraphDBPath isolates each canonical checkout inside the namespace of its shared git common directory.
func GraphDBPath(stateDir, repoRoot string) (dbPath string, repoDir string, checkoutHash string, err error) {
	checkout, err := canonicalDirectory(repoRoot)
	if err != nil {
		return "", "", "", err
	}
	repoDir, err = GraphRepoDir(stateDir, checkout)
	if err != nil {
		return "", "", "", err
	}
	checkoutHash = pathHash(checkout)
	return filepath.Join(repoDir, checkoutHash+".db"), repoDir, checkoutHash, nil
}

func pathHash(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:8])
}
