//go:build !windows

package identitybundle

func restrictPrivateKeyFile(string) error { return nil }
