package wsl

import (
	"encoding/binary"
	"slices"
	"testing"
	"unicode/utf16"
)

func utf16le(text string) []byte {
	units := utf16.Encode([]rune(text))
	out := make([]byte, 2*len(units))
	for i, unit := range units {
		binary.LittleEndian.PutUint16(out[2*i:], unit)
	}
	return out
}

func TestParseDistrosReadsBothEncodings(t *testing.T) {
	want := []string{"Ubuntu", "Debian-12"}
	listing := "\ufeffUbuntu\r\ndocker-desktop\r\nDocker-Desktop-Data\r\nDebian-12\r\n\r\nbad:name\r\n"
	for name, raw := range map[string][]byte{"utf-8": []byte(listing), "utf-16": utf16le(listing)} {
		if got := ParseDistros(raw); !slices.Equal(got, want) {
			t.Errorf("%s: ParseDistros = %q, want %q", name, got, want)
		}
	}
}

func TestRoot(t *testing.T) {
	for path, want := range map[string]string{
		`\\wsl$\Ubuntu\home\me\.claude`:            `\\wsl$\Ubuntu`,
		`\\WSL.LOCALHOST\Ubuntu\home\me`:           `\\WSL.LOCALHOST\Ubuntu`,
		`//wsl.localhost/Debian-12/home/me/.codex`: `\\wsl.localhost\Debian-12`,
		`\\wsl$\Ubuntu`:                            `\\wsl$\Ubuntu`,
		`\\wsl$\`:                                  "",
		`\\server\share\home`:                      "",
		`C:\Users\me\.claude`:                      "",
		`/home/me/.claude`:                         "",
	} {
		got, ok := Root(path)
		if got != want || ok != (want != "") {
			t.Errorf("Root(%q) = %q, %v; want %q", path, got, ok, want)
		}
	}
}

func TestHostPath(t *testing.T) {
	root := `\\wsl$\Ubuntu`
	for path, want := range map[string]string{
		"/home/me/repo":         `\\wsl$\Ubuntu\home\me\repo`,
		"/home/me/repo/a.go":    `\\wsl$\Ubuntu\home\me\repo\a.go`,
		"/mnt/c/work/app":       `C:\work\app`,
		"/mnt/d":                `D:\`,
		"/mnt/c/":               `C:\`,
		"/mnt/wslg/runtime-dir": `\\wsl$\Ubuntu\mnt\wslg\runtime-dir`,
		"/":                     `\\wsl$\Ubuntu\`,
		"/C:/Users/me/repo":     `C:\Users\me\repo`,
		"/d:":                   `D:\`,
		"/C:x":                  `\\wsl$\Ubuntu\C:x`,
		"relative/a.go":         "relative/a.go",
		`C:\Users\me`:           `C:\Users\me`,
		"//unc/share":           "//unc/share",
		"":                      "",
	} {
		if got := HostPath(root, path); got != want {
			t.Errorf("HostPath(%q) = %q, want %q", path, got, want)
		}
	}
	if got := HostPath("", "/home/me"); got != "/home/me" {
		t.Errorf("HostPath without a root = %q, want the path unchanged", got)
	}
}
