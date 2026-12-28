//go:build !windows && !unix

package dl

func lockFile(string) (func(), error) { return func() {}, nil }
