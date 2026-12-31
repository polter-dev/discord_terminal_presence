//go:build windows

package service

import "os"

var CurrentUID = func() string {
	return "-1"
}

func keepOwner(string, os.FileInfo) error {
	return nil
}
