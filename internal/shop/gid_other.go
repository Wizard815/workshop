//go:build !unix

package shop

func fileGID(string) (string, bool) { return "", false }
