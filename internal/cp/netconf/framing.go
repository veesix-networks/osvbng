// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

// The two framings of rfc6242 (NC-42, NC-43): end-of-message, the
// sequence ]]>]]> after every message (4.3), used for the hellos and
// for the rest of a session with a base:1.0 peer; and chunked (4.2),
// used after the hellos when both peers advertise base:1.1. The
// chunked decoder follows the ABNF: a chunk is LF HASH chunk-size LF
// chunk-data, chunk-size decimal digits without a leading zero and at
// most 4294967295, the end of a message LF HASH HASH LF; an invalid
// chunk header or size ends the session (4.2's MUST), and every
// message is bounded so no peer can grow a buffer without limit.

const eom = "]]>]]>"

// maxMessage bounds one message, in either framing: a whole running
// tree of a large deployment is well under it, and a peer that sends
// more is not a NETCONF client.
const maxMessage = 64 << 20

// errFraming is a framing violation rfc6242 4.2 ends the session on.
var errFraming = errors.New("framing error")

// errTooBig is a message past maxMessage.
var errTooBig = errors.New("message exceeds the size this server reads")

type framer struct {
	r       *bufio.Reader
	w       io.Writer
	chunked bool
	// wmu serializes writes: the session loop's replies and the
	// subscriptions' notifications share one channel (rfc5277 6.1,
	// rfc8640 6) and a message is never interleaved with another.
	wmu sync.Mutex
}

func newFramer(rw io.ReadWriter) *framer {
	return &framer{r: bufio.NewReaderSize(rw, 64<<10), w: rw}
}

// read returns the next message, without its framing.
func (f *framer) read() ([]byte, error) {
	if f.chunked {
		return f.readChunked()
	}
	return f.readEOM()
}

// readEOM reads up to and excluding the ]]>]]> sequence (rfc6242 4.3).
func (f *framer) readEOM() ([]byte, error) {
	var buf bytes.Buffer
	for {
		b, err := f.r.ReadByte()
		if err != nil {
			return nil, err
		}
		buf.WriteByte(b)
		if buf.Len() > maxMessage {
			return nil, errTooBig
		}
		if b == '>' && bytes.HasSuffix(buf.Bytes(), []byte(eom)) {
			return bytes.TrimSpace(buf.Bytes()[:buf.Len()-len(eom)]), nil
		}
	}
}

// readChunked reads one chunked message (rfc6242 4.2).
func (f *framer) readChunked() ([]byte, error) {
	var buf bytes.Buffer
	for {
		// LF HASH. A peer that ended its hello's ]]>]]> with a newline
		// leaves one more LF in front of its first chunk; extra LFs are
		// read past, the HASH is required.
		b, err := f.r.ReadByte()
		if err != nil {
			return nil, err
		}
		if b != '\n' {
			return nil, fmt.Errorf("%w: chunk header does not start with LF", errFraming)
		}
		for b == '\n' {
			if b, err = f.r.ReadByte(); err != nil {
				return nil, err
			}
		}
		if b != '#' {
			return nil, fmt.Errorf("%w: chunk header does not start with LF HASH", errFraming)
		}
		header, err := f.r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		header = header[:len(header)-1]
		if header == "#" {
			// end-of-chunks: LF HASH HASH LF.
			if buf.Len() == 0 {
				return nil, fmt.Errorf("%w: a message needs at least one chunk", errFraming)
			}
			return buf.Bytes(), nil
		}
		if header == "" || header[0] == '0' || len(header) > 10 {
			return nil, fmt.Errorf("%w: chunk-size %q", errFraming, header)
		}
		size, err := strconv.ParseUint(header, 10, 64)
		if err != nil || size > 4294967295 {
			return nil, fmt.Errorf("%w: chunk-size %q", errFraming, header)
		}
		if uint64(buf.Len())+size > maxMessage {
			return nil, errTooBig
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(f.r, data); err != nil {
			return nil, err
		}
		buf.Write(data)
	}
}

// write sends one message in the session's framing.
func (f *framer) write(msg []byte) error {
	var out bytes.Buffer
	if f.chunked {
		fmt.Fprintf(&out, "\n#%d\n", len(msg))
		out.Write(msg)
		out.WriteString("\n##\n")
	} else {
		out.Write(msg)
		out.WriteString(eom)
	}
	f.wmu.Lock()
	defer f.wmu.Unlock()
	_, err := f.w.Write(out.Bytes())
	return err
}
