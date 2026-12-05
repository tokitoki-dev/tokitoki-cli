package usage

import "testing"

func TestNormalizeClientReportsTheRawSource(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "claude vscode plugin",
			raw:  "claude-vscode",
			want: "claude-vscode",
		},
		{
			name: "codex vscode plugin",
			raw:  "codex_vscode",
			want: "codex_vscode",
		},
		{
			name: "codex cli",
			raw:  "codex_cli_rs",
			want: "codex_cli_rs",
		},
		{
			name: "claude sdk",
			raw:  "sdk-ts",
			want: "sdk-ts",
		},
		{
			name: "casing is preserved",
			raw:  "Codex Desktop",
			want: "Codex Desktop",
		},
		{
			name: "unknown preserved",
			raw:  "Custom IDE",
			want: "Custom IDE",
		},
		{
			name: "surrounding space trimmed",
			raw:  "  claude-desktop \n",
			want: "claude-desktop",
		},
		{
			name: "empty stays empty",
			raw:  "",
			want: "",
		},
		{
			name: "blank collapses to empty",
			raw:  "   ",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeClient(tt.raw); got != tt.want {
				t.Fatalf("NormalizeClient(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

// An agent inside WSL records Linux paths; a Windows scan must still read
// them as absolute and keep their form for the scanner to translate.
func TestLinuxPathsAreAbsoluteEverywhere(t *testing.T) {
	path, name, ok := ProjectFromCWD("/home/me/repo/")
	if !ok || path != "/home/me/repo" || name != "repo" {
		t.Fatalf("ProjectFromCWD = %q, %q, %v; want /home/me/repo, repo", path, name, ok)
	}
	if _, _, ok := ProjectFromCWD("/"); ok {
		t.Fatal("the filesystem root names no project")
	}
	for _, c := range []struct{ cwd, recorded, want string }{
		{"/home/me/repo", "src/a.go", "/home/me/repo/src/a.go"},
		{"/home/me/repo", "/etc/../tmp/b.go", "/tmp/b.go"},
		{"", "/home/me/c.go", "/home/me/c.go"},
	} {
		if got := ResolvePath(c.cwd, c.recorded); got != c.want {
			t.Errorf("ResolvePath(%q, %q) = %q, want %q", c.cwd, c.recorded, got, c.want)
		}
	}
	if !IsAbs("/home/me") || IsAbs("relative") {
		t.Fatal("IsAbs misjudged a path")
	}
}
