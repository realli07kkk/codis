// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"math"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// The reactor owns raw, non-blocking socket buffers, so it cannot reuse the
// redis.Decoder/FrameScanner pair (both wrap a blocking io.Reader). These two
// scanners cut one complete RESP frame out of an in-memory buffer. They follow
// the exact acceptance rules of redis.FrameScanner (client commands) and
// redis.RespFrameScanner (backend replies), including the canonical-form
// tracking that decides whether a reply frame can be forwarded verbatim.

// errNeedMore means the buffer does not hold a complete frame yet.
var errNeedMore = errors.New("reactor: incomplete frame")

const maxFrameHeaderLen = 64

// scannedCommand is one client command cut out of the client stream.
type scannedCommand struct {
	// n is the frame length in bytes.
	n int
	// empty marks an empty inline line, which the legacy loop also ignores.
	empty bool
	// nargs is the number of arguments (1 for the inline form).
	nargs int
	// canonical reports whether every integer header used the canonical form
	// and the command name was present. Only canonical frames may skip the AST.
	canonical bool
	// op is argv[0]; key is argv[1] (the hash key the raw path routes by).
	op, key []byte
}

func scanCommandFrame(b []byte) (scannedCommand, error) {
	if len(b) == 0 {
		return scannedCommand{}, errNeedMore
	}
	if b[0] != byte(redis.TypeArray) {
		return scanInlineCommand(b)
	}
	pos := 1
	n, canonical, err := readFrameIntLine(b, &pos)
	if err != nil {
		return scannedCommand{}, err
	}
	switch {
	case n <= 0:
		return scannedCommand{}, redis.ErrBadArrayLen
	case n > redis.MaxArrayLen:
		return scannedCommand{}, redis.ErrBadArrayLenTooLong
	}
	cmd := scannedCommand{nargs: n, canonical: canonical}
	for i := 0; i < n; i++ {
		if pos >= len(b) {
			return scannedCommand{}, errNeedMore
		}
		if b[pos] != byte(redis.TypeBulkBytes) {
			return scannedCommand{}, redis.ErrBadMultiBulkContent
		}
		pos++
		m, can, err := readFrameIntLine(b, &pos)
		if err != nil {
			return scannedCommand{}, err
		}
		cmd.canonical = cmd.canonical && can
		switch {
		case m < -1:
			return scannedCommand{}, redis.ErrBadBulkBytesLen
		case m > redis.MaxBulkBytesLen:
			return scannedCommand{}, redis.ErrBadBulkBytesLenTooLong
		case m == -1:
			// A nil argument; the AST encoder writes it back as $-1.
		default:
			if m > len(b) || pos+m+2 > len(b) {
				return scannedCommand{}, errNeedMore
			}
			if b[pos+m] != '\r' || b[pos+m+1] != '\n' {
				return scannedCommand{}, redis.ErrBadCRLFEnd
			}
			switch i {
			case 0:
				cmd.op = b[pos : pos+m]
			case 1:
				cmd.key = b[pos : pos+m]
			}
			pos += m + 2
		}
	}
	cmd.n = pos
	cmd.canonical = cmd.canonical && cmd.op != nil
	return cmd, nil
}

func scanInlineCommand(b []byte) (scannedCommand, error) {
	idx := bytes.IndexByte(b, '\n')
	if idx < 0 {
		if len(b) > redis.MaxBulkBytesLen {
			return scannedCommand{}, errors.New("reactor: inline command too long")
		}
		return scannedCommand{}, errNeedMore
	}
	if idx == 0 || b[idx-1] != '\r' {
		return scannedCommand{}, redis.ErrBadCRLFEnd
	}
	n := idx + 1
	if n == 2 {
		return scannedCommand{n: n, empty: true}, nil
	}
	line := b[:n-2]
	op := line
	if sp := bytes.IndexByte(line, ' '); sp >= 0 {
		op = line[:sp]
	}
	return scannedCommand{n: n, nargs: 1, op: op}, nil
}

// readFrameIntLine parses "<int>\r\n" at b[*pos:] and advances *pos.
func readFrameIntLine(b []byte, pos *int) (int, bool, error) {
	if *pos >= len(b) {
		return 0, false, errNeedMore
	}
	rel := bytes.IndexByte(b[*pos:], '\n')
	if rel < 0 {
		if len(b)-*pos > maxFrameHeaderLen {
			return 0, false, redis.ErrBadCRLFEnd
		}
		return 0, false, errNeedMore
	}
	end := *pos + rel
	if end == *pos || b[end-1] != '\r' {
		return 0, false, redis.ErrBadCRLFEnd
	}
	if rel > maxFrameHeaderLen {
		return 0, false, errors.New("reactor: frame header too long")
	}
	body := b[*pos : end-1]
	v, err := redis.Btoi64(body)
	if err != nil {
		return 0, false, err
	}
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false, errors.New("reactor: integer overflow")
	}
	*pos = end + 1
	return int(v), isCanonicalFrameInt(body, v), nil
}

// isCanonicalFrameInt mirrors redis's isCanonicalInt: it reports whether the
// header text is exactly what the RESP encoder emits for the same value.
func isCanonicalFrameInt(b []byte, v int64) bool {
	if v == 0 {
		return len(b) == 1 && b[0] == '0'
	}
	if v < 0 {
		if len(b) < 2 || b[0] != '-' {
			return false
		}
		b = b[1:]
	}
	if len(b) == 0 || b[0] == '0' {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// scanReplyFrame cuts one complete backend reply out of the read buffer and
// reports its RESP type plus whether it used the canonical form.
func scanReplyFrame(b []byte) (int, redis.RespType, bool, error) {
	pos := 0
	typ, canonical, err := scanReplyValue(b, &pos, 0)
	if err != nil {
		return 0, 0, false, err
	}
	return pos, typ, canonical, nil
}

func scanReplyValue(b []byte, pos *int, depth int) (redis.RespType, bool, error) {
	if depth > 512 {
		return 0, false, errors.New("reactor: resp frame nesting too deep")
	}
	if *pos >= len(b) {
		return 0, false, errNeedMore
	}
	typ := redis.RespType(b[*pos])
	*pos = *pos + 1

	switch typ {
	case redis.TypeString, redis.TypeError, redis.TypeInt:
		if err := skipFrameTextLine(b, pos); err != nil {
			return 0, false, err
		}
		return typ, true, nil

	case redis.TypeBulkBytes:
		n, canonical, err := readFrameIntLine(b, pos)
		if err != nil {
			return 0, false, err
		}
		switch {
		case n < -1:
			return 0, false, redis.ErrBadBulkBytesLen
		case n > redis.MaxBulkBytesLen:
			return 0, false, redis.ErrBadBulkBytesLenTooLong
		case n == -1:
			return typ, canonical, nil
		}
		if n > len(b) || *pos+n+2 > len(b) {
			return 0, false, errNeedMore
		}
		if b[*pos+n] != '\r' || b[*pos+n+1] != '\n' {
			return 0, false, redis.ErrBadCRLFEnd
		}
		*pos += n + 2
		return typ, canonical, nil

	case redis.TypeArray:
		n, canonical, err := readFrameIntLine(b, pos)
		if err != nil {
			return 0, false, err
		}
		switch {
		case n < -1:
			return 0, false, redis.ErrBadArrayLen
		case n > redis.MaxArrayLen:
			return 0, false, redis.ErrBadArrayLenTooLong
		case n == -1:
			return typ, canonical, nil
		}
		for i := 0; i < n; i++ {
			_, can, err := scanReplyValue(b, pos, depth+1)
			if err != nil {
				return 0, false, err
			}
			canonical = canonical && can
		}
		return typ, canonical, nil

	default:
		return 0, false, errors.Errorf("reactor: bad resp type %s", typ)
	}
}

// skipFrameTextLine validates and skips a "<text>\r\n" line (used for the
// string/error/integer reply types, whose body is free-form text).
func skipFrameTextLine(b []byte, pos *int) error {
	if *pos >= len(b) {
		return errNeedMore
	}
	rel := bytes.IndexByte(b[*pos:], '\n')
	if rel < 0 {
		return errNeedMore
	}
	end := *pos + rel
	if end == *pos || b[end-1] != '\r' {
		return redis.ErrBadCRLFEnd
	}
	*pos = end + 1
	return nil
}
