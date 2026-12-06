// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"io"
	"os"

	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

// pitrCopyBufferSize is the fallback copy buffer. 4MB keeps a large AOF segment
// copy close to the storage throughput while staying small enough that the
// per-job allocation is negligible.
const pitrCopyBufferSize = 4 << 20

// cloneFileFunc is the platform clone implementation. Tests replace it to
// exercise the copy fallback on filesystems that do support reflink.
var cloneFileFunc = cloneFile

// cloneOrCopyFile creates dst as a snapshot of src. It first tries an O(1)
// reflink/COW clone (FICLONE on Linux, clonefile on macOS); when the platform
// or filesystem does not support cloning (EOPNOTSUPP / EXDEV / EINVAL / ...) it
// transparently falls back to a full buffered copy. Both paths produce a
// byte-identical file, so drift detection and restore are unaffected.
func cloneOrCopyFile(src, dst string) error {
	if err := cloneFileFunc(src, dst); err == nil {
		return nil
	} else {
		log.Debugf("pitr snapshot: clone %s -> %s unavailable, falling back to copy: %v", src, dst, err)
	}
	// A failed clone may have left a partial destination.
	_ = os.Remove(dst)
	return copyFileBuffer(src, dst, pitrCopyBufferSize)
}

// copyFileBuffer copies src to dst through a fixed-size buffer.
func copyFileBuffer(src, dst string, size int) error {
	in, err := os.Open(src)
	if err != nil {
		return errors.Trace(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return errors.Trace(err)
	}
	buf := make([]byte, size)
	// Wrap both ends so io.CopyBuffer cannot take a WriterTo/ReaderFrom fast
	// path that would ignore our buffer.
	if _, err := io.CopyBuffer(struct{ io.Writer }{out}, struct{ io.Reader }{in}, buf); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return errors.Trace(err)
	}
	return errors.Trace(out.Close())
}
