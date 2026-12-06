// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build linux

package topom

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// cloneFile makes dst a reflink (copy-on-write) clone of src via FICLONE.
// Filesystems without reflink support (ext4, plain tmpfs, ...) return an error
// and the caller falls back to a full copy.
func cloneFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return errors.Trace(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return errors.Trace(err)
	}
	err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
		return errors.Trace(err)
	}
	return nil
}
