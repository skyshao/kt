// Package modules implements kt's control-plane check, apply, disk, and report engines.
package modules

import (
	"embed"
	"os"
	"path/filepath"
)

//go:embed scripts/*.sh
var embeddedScripts embed.FS

// LoadScript loads a shell script from the workspace if present, falling back to the embedded copy.
func LoadScript(rootDir, relPath, embeddedName string) (string, error) {
	if rootDir != "" && relPath != "" {
		if b, err := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(relPath))); err == nil {
			return string(b), nil
		}
	}
	b, err := embeddedScripts.ReadFile("scripts/" + embeddedName)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
