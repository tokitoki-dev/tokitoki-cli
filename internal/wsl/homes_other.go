//go:build !windows

package wsl

import "context"

// Homes lists nothing outside Windows: there is no WSL to reach into.
func Homes(context.Context) []Home { return nil }
