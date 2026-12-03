//go:build !linux

package cacheprobe

import "errors"

// readMeta is not supported off Linux: the name encoding of rclone's local
// backend differs there, so every answer is Unknown.
func readMeta(string) ([]byte, error) {
	return nil, errors.New("cacheprobe: unsupported platform")
}
