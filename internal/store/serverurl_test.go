package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestServerURLOverride(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content *string
		want    string
		wantErr bool
	}{
		{name: "no file", content: nil, want: ""},
		{name: "empty file", content: ptr(" \n"), want: ""},
		{name: "url", content: ptr("http://localhost:9093\n"), want: "http://localhost:9093"},
		{name: "not a url", content: ptr("localhost:9093"), wantErr: true},
		{name: "other scheme", content: ptr("ftp://tokitoki.dev"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.content != nil {
				if err := os.MkdirAll(filepath.Join(dir, configDirName), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, configDirName, ServerURLFile), []byte(*tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ServerURLOverride(dir)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ServerURLOverride() error = %v, want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("ServerURLOverride() = %q, want %q", got, tc.want)
			}
		})
	}
}

func ptr(s string) *string { return &s }
