package wsconn

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFrameReaderCopyIsExactAndTrimmed(t *testing.T) {
	fr := &frameReader{}
	msg, err := fr.readAll(bytes.NewReader(bytes.Repeat([]byte{'x'}, frameBufferRetained)))
	require.NoError(t, err)
	assert.Len(t, msg, frameBufferRetained)
	assert.Equal(t, len(msg), cap(msg))
	fr.trim()
	assert.Equal(t, frameBufferRetained, cap(fr.buf), "a buffer within the cap is kept")

	// Past the cap the buffer is handed over instead of copied, having grown
	// by at most a quarter.
	msg, err = fr.readAll(bytes.NewReader(bytes.Repeat([]byte{'x'}, frameBufferRetained+1)))
	require.NoError(t, err)
	assert.Len(t, msg, frameBufferRetained+1)
	assert.LessOrEqual(t, cap(msg), frameBufferRetained+frameBufferRetained/4)
	assert.Nil(t, fr.buf, "a buffer past the cap is not kept")
}
