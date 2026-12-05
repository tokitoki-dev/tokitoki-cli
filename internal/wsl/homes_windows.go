package wsl

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Homes lists the home directories of the distributions running now.
//
// Only running ones: reaching a stopped distribution's share boots it, and a
// scan must never start a Linux VM. A distribution an agent has just been
// used in is still running, and one stopped since keeps its data until the
// next scan that finds it up.
func Homes(ctx context.Context) []Home {
	root := os.Getenv("SystemRoot")
	if !filepath.IsAbs(root) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(root, "System32", "wsl.exe"), "--list", "--quiet", "--running") // #nosec G204 -- fixed system binary and arguments
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	raw, err := cmd.Output()
	if err != nil {
		return nil
	}
	var homes []Home
	for _, distro := range ParseDistros(raw) {
		if ctx.Err() != nil {
			break
		}
		share := `\\wsl$\` + distro
		entries, err := os.ReadDir(filepath.Join(share, "home"))
		if err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					homes = append(homes, Home{Distro: distro, Path: filepath.Join(share, "home", entry.Name())})
				}
			}
		}
		if _, err := os.ReadDir(filepath.Join(share, "root")); err == nil {
			homes = append(homes, Home{Distro: distro, Path: filepath.Join(share, "root")})
		}
	}
	return homes
}
