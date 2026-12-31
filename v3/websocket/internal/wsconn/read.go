package wsconn

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"github.com/gofiber/utils/v2"
)

const (
	frameBufferInitial  = 512
	frameBufferRetained = 64 << 10
)

var framePool = sync.Pool{New: func() any { return new(frameReader) }}

type frameReader struct {
	buf   []byte
	probe [1]byte
}

// ReadMessage reads the next data message and returns a buffer the caller owns.
// Without a read limit to count against, the library reads it whole, which is
// one cancellable call instead of one per Read of a NextReader, and the caller
// gets an exact-size copy. With one, that holds for a message up to
// frameBufferRetained, read into a pooled buffer; a larger one is returned in the
// buffer it was read into, grown by at most a quarter past its size. On error p
// is nil.
func (c *Conn) ReadMessage() (messageType int, p []byte, err error) {
	if c.readLimit > 0 {
		messageType, r, err := c.NextReader()
		if err != nil {
			return messageType, nil, err
		}
		fr := framePool.Get().(*frameReader)
		p, err = fr.readAll(r)
		fr.release()
		return messageType, p, err
	}
	if err := c.beginRead(); err != nil {
		return -1, nil, err
	}
	typ, p, err := c.ws.Read(c.readDeadline.ctx)
	if err := c.endRead(err); err != nil {
		return -1, nil, err
	}
	return int(typ), utils.CopyBytes(p), nil // p is the library's until the next read
}

// ReadJSON reads the next message and decodes the JSON value it starts with
// into v.
func (c *Conn) ReadJSON(v any) error {
	_, p, err := c.ReadMessage()
	if err != nil {
		return err
	}
	err = json.NewDecoder(bytes.NewReader(p)).Decode(v)
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// readAll reads r to EOF.
func (fr *frameReader) readAll(r io.Reader) ([]byte, error) {
	buf := fr.buf[:0]
	if cap(buf) == 0 {
		buf = make([]byte, 0, frameBufferInitial)
	}
	for {
		if len(buf) == cap(buf) {
			// Probe one byte so a message that exactly fills the buffer does not double it.
			n, err := r.Read(fr.probe[:])
			if n > 0 {
				buf = append(grow(buf), fr.probe[0])
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				fr.buf = buf
				return nil, err
			}
			continue
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fr.buf = buf
			return nil, err
		}
	}
	if cap(buf) > frameBufferRetained {
		// Too big for the pool: the caller takes it as it is, rather than
		// paying for a second copy of a large message.
		fr.buf = nil
		return buf, nil
	}
	fr.buf = buf
	return utils.CopyBytes(buf), nil
}

// grow makes room for at least one more byte: doubling up to the size the
// pool retains, then by a quarter, as append would, so a large message ends
// in a buffer at most 25% bigger than itself.
func grow(buf []byte) []byte {
	c := cap(buf)
	if c < frameBufferRetained {
		c = min(2*c, frameBufferRetained)
	} else {
		c += c / 4
	}
	grown := make([]byte, len(buf), c)
	copy(grown, buf)
	return grown
}

func (fr *frameReader) release() {
	fr.trim()
	framePool.Put(fr)
}

// trim drops a buffer that grew past frameBufferRetained.
func (fr *frameReader) trim() {
	if cap(fr.buf) > frameBufferRetained {
		fr.buf = nil
	}
}
