// Package wsl finds the home directories of the Windows Subsystem for Linux
// distributions a Windows user runs, and turns the Linux paths that agents
// running inside them record into paths Windows can open.
//
// Agents run inside WSL keep their data in the distribution's own home
// directory, which Windows reaches through the \\wsl$\<distribution> share.
// What they record is Linux's view: a working directory /home/me/repo, a file
// /mnt/c/work/app.go. Those mean nothing to Windows until translated.
package wsl

import (
	"encoding/binary"
	"strings"
	"unicode"
	"unicode/utf16"
)

// Home is one user's home directory inside a distribution, as Windows reaches
// it: \\wsl$\Ubuntu\home\me.
type Home struct {
	Distro string
	Path   string
}

// shares are the two names Windows serves WSL distributions under.
var shares = []string{`wsl$`, `wsl.localhost`}

// ParseDistros reads the distribution names `wsl.exe --list --quiet` prints.
// wsl.exe writes UTF-16 unless WSL_UTF8 is set, so both are accepted. Docker
// Desktop's distributions hold no user data and are left out.
func ParseDistros(raw []byte) []string {
	text := string(raw)
	if strings.ContainsRune(text, 0) {
		units := make([]uint16, 0, len(raw)/2)
		for i := 0; i+1 < len(raw); i += 2 {
			units = append(units, binary.LittleEndian.Uint16(raw[i:]))
		}
		text = string(utf16.Decode(units))
	}
	var distros []string
	for _, line := range strings.Split(text, "\n") {
		name := strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
		if !validDistro(name) || strings.HasPrefix(strings.ToLower(name), "docker-desktop") {
			continue
		}
		distros = append(distros, name)
	}
	return distros
}

func validDistro(name string) bool {
	if name == "" || strings.HasSuffix(name, ".") || strings.ContainsAny(name, `/\:<>"|?*`) {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// Root reports the distribution share a Windows path lies in, \\wsl$\Ubuntu
// for \\wsl$\Ubuntu\home\me\.claude, or false for a path outside WSL.
func Root(path string) (string, bool) {
	normalized := strings.ReplaceAll(path, "/", `\`)
	rest, ok := strings.CutPrefix(normalized, `\\`)
	if !ok {
		return "", false
	}
	share, rest, _ := strings.Cut(rest, `\`)
	distro, _, _ := strings.Cut(rest, `\`)
	if distro == "" {
		return "", false
	}
	for _, known := range shares {
		if strings.EqualFold(share, known) {
			return `\\` + share + `\` + distro, true
		}
	}
	return "", false
}

// HostPath turns a path an agent recorded inside the distribution at root
// into one Windows can open: a Windows drive mounted under /mnt becomes that
// drive again (/mnt/c/work → C:\work), so a repository is the same folder
// whichever side worked in it, and any other absolute path is reached through
// the distribution's share (/home/me/repo → \\wsl$\Ubuntu\home\me\repo).
// A drive behind a slash, /C:/work, is how a file URI names a Windows path; it
// is that drive too (C:\work). Anything else — empty, relative, already a Windows path — is returned as
// it is.
func HostPath(root, path string) string {
	if root == "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return path
	}
	if drive, rest, ok := slashedDrive(path); ok {
		return drive + `:\` + strings.ReplaceAll(rest, "/", `\`)
	}
	if drive, rest, ok := mountedDrive(path); ok {
		return drive + `:\` + strings.ReplaceAll(rest, "/", `\`)
	}
	return root + strings.ReplaceAll(path, "/", `\`)
}

// mountedDrive splits /mnt/c/work into drive C and the rest, work.
func mountedDrive(path string) (drive, rest string, ok bool) {
	after, ok := strings.CutPrefix(path, "/mnt/")
	if !ok || after == "" {
		return "", "", false
	}
	letter, rest, _ := strings.Cut(after, "/")
	if len(letter) != 1 || !unicode.IsLetter(rune(letter[0])) || letter[0] > unicode.MaxASCII {
		return "", "", false
	}
	return strings.ToUpper(letter), strings.TrimSuffix(rest, "/"), true
}

// slashedDrive splits /C:/work into drive C and the rest, work.
func slashedDrive(path string) (drive, rest string, ok bool) {
	if len(path) < 3 || path[0] != '/' || path[2] != ':' || !isASCIILetter(path[1]) {
		return "", "", false
	}
	if len(path) > 3 && path[3] != '/' {
		return "", "", false
	}
	return strings.ToUpper(path[1:2]), strings.Trim(path[3:], "/"), true
}

func isASCIILetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
