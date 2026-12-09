package usage

import (
	"errors"
	"fmt"
)

// UnreadableFiles lists the source files a provider passed over because it
// could not read them — no permission, an I/O error, a database it cannot
// open — and why.
//
// One such file must not cost the rest: a transcript left owned by root by
// `sudo claude` would otherwise stop every scan at the same place, for good,
// and nothing after it would ever be read. So a provider reads past it and
// returns what it did read together with this error, and the scanner stores
// those entries, logs each file, and leaves the files unrecorded so they are
// read again once they can be.
//
// The zero value is ready to use.
type UnreadableFiles struct {
	paths []string
	errs  []error
}

// Add records path as unreadable because of err. An err that is itself an
// UnreadableFiles — what a nested reader returned — is merged in instead,
// keeping the files it names.
func (u *UnreadableFiles) Add(path string, err error) {
	if err == nil {
		return
	}
	var nested *UnreadableFiles
	if errors.As(err, &nested) {
		u.paths = append(u.paths, nested.paths...)
		u.errs = append(u.errs, nested.errs...)
		return
	}
	u.paths = append(u.paths, path)
	u.errs = append(u.errs, err)
}

// Err returns u as an error, or nil when no file was passed over.
func (u *UnreadableFiles) Err() error {
	if u == nil || len(u.paths) == 0 {
		return nil
	}
	return u
}

func (u *UnreadableFiles) Error() string {
	if len(u.paths) == 1 {
		return fmt.Sprintf("could not read %s: %v", u.paths[0], u.errs[0])
	}
	return fmt.Sprintf("could not read %d files, first %s: %v", len(u.paths), u.paths[0], u.errs[0])
}

// Each calls fn for every file passed over, in the order they were met.
func (u *UnreadableFiles) Each(fn func(path string, err error)) {
	for i, path := range u.paths {
		fn(path, u.errs[i])
	}
}

// AsUnreadable returns the files err names as passed over, if that is what
// err is.
func AsUnreadable(err error) (*UnreadableFiles, bool) {
	var unreadable *UnreadableFiles
	ok := errors.As(err, &unreadable)
	return unreadable, ok
}

// Fatal reports whether err should stop a provider: any error but files it
// read past.
func Fatal(err error) bool {
	if err == nil {
		return false
	}
	_, unreadable := AsUnreadable(err)
	return !unreadable
}
