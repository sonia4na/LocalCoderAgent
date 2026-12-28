//go:build !windows && !unix

package dl

func LockFile(string) (func(), error) { return func() {}, nil }
