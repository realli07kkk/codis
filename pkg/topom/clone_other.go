// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build !linux && !darwin

package topom

import (
	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// cloneFile is unsupported on this platform; callers fall back to a copy.
func cloneFile(src, dst string) error {
	return errors.New("file cloning is not supported on this platform")
}
