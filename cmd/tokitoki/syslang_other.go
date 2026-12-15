//go:build !darwin && !windows

package main

// osLanguage: elsewhere the locale environment ($LANG and friends) is the
// system's language.
func osLanguage() string { return "" }
