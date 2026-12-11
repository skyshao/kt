// Package modules implements kt's control-plane check, apply, disk, and report engines.
package modules

import (
	"embed"
)

//go:embed scripts/*.sh
var embeddedScripts embed.FS

// LoadScript loads an embedded probe or operational shell script by name.
func LoadScript(embeddedName string) (string, error) {
	b, err := embeddedScripts.ReadFile("scripts/" + embeddedName)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
