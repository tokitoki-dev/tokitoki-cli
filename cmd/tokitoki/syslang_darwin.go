package main

import (
	"os/exec"
	"strings"
)

// osLanguage is the language macOS shows its own menus in: the first of the
// user's preferred languages, which a terminal's $LANG often is not.
func osLanguage() string {
	out, err := exec.Command("defaults", "read", "-g", "AppleLanguages").Output()
	if err != nil {
		return ""
	}
	// (\n    "zh-Hans-JP",\n    "en-JP"\n)
	for _, line := range strings.Split(string(out), "\n") {
		if v := strings.Trim(strings.TrimSpace(line), `",()`); v != "" {
			return v
		}
	}
	return ""
}
