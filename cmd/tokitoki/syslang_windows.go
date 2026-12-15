package main

import (
	"golang.org/x/sys/windows"
)

// osLanguage is the language Windows shows its own menus in.
func osLanguage() string {
	langs, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME)
	if err != nil || len(langs) == 0 {
		return ""
	}
	return langs[0]
}
