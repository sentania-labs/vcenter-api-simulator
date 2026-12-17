//go:build !unix

package control

func syncStateDirectory(string) error { return nil }
