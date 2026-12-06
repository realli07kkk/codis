// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build darwin

package topom

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// cloneFile makes dst a copy-on-write clone of src via clonefile(2), which is
// O(1) on APFS. Filesystems without clone support (e.g. a network mount)
// return an error and the caller falls back to a full copy.
func cloneFile(src, dst string) error {
	// clonefile(2) requires the destination not to exist.
	_ = os.Remove(dst)
	if err := unix.Clonefile(src, dst, 0); err != nil {
		return errors.Trace(err)
	}
	return nil
}
