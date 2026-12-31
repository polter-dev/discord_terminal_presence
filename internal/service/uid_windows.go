//go:build windows

package service

import "os"

func currentUID() string {
	return "-1"
}

func keepOwner(string, os.FileInfo) error {
	return nil
}

func isUnwritable(string) bool {
	return false
}
