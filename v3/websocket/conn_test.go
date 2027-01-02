package websocket

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/contrib/v3/websocket/internal/wsconn"
	"github.com/gofiber/fiber/v3"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dialTestApp dials the app setupTestApp serves with a gorilla client.
func dialTestApp(t *testing.T) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("nothing within five seconds")
	}
	var zero T
	return zero
}

// A deadline moved while a read waits applies to that read, as on a net.Conn.
func TestReadDeadlineExtendedDuringRead(t *testing.T) {
	got := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		require.NoError(t, c.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
		go func() {
			time.Sleep(50 * time.Millisecond)
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		}()
		_, _, err := c.ReadMessage()
		got <- err
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	time.Sleep(200 * time.Millisecond)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("late")))
	require.NoError(t, receive(t, got))
}

// A deadline that passes between reads only fails a read started before it is moved.
func TestReadDeadlinePassedBetweenReads(t *testing.T) {
	got := make(chan error, 2)
	app := setupTestApp(Config{}, func(c *Conn) {
		require.NoError(t, c.SetReadDeadline(time.Now().Add(20*time.Millisecond)))
		time.Sleep(50 * time.Millisecond)
		require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
		_, _, err := c.ReadMessage()
		got <- err
		require.NoError(t, c.SetReadDeadline(time.Now().Add(-time.Second)))
		_, _, err = c.ReadMessage()
		got <- err
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("in time")))
	require.NoError(t, receive(t, got))
	err := receive(t, got)
	var ne interface{ Timeout() bool }
	require.ErrorAs(t, err, &ne)
	assert.True(t, ne.Timeout())
}

// A deadline too far ahead for a time.Duration has not passed.
func TestDeadlineFarAhead(t *testing.T) {
	got := make(chan error, 2)
	app := setupTestApp(Config{}, func(c *Conn) {
		far := time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)
		require.NoError(t, c.SetReadDeadline(far))
		require.NoError(t, c.SetWriteDeadline(far))
		_, _, err := c.ReadMessage()
		got <- err
		got <- c.WriteMessage(TextMessage, []byte("reply"))
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("hi")))
	require.NoError(t, receive(t, got))
	require.NoError(t, receive(t, got))
}

// A deadline that passes while a read waits fails it with a timeout, and the
// writes after it report that timeout rather than a closed connection.
func TestReadDeadlineInterruptsRead(t *testing.T) {
	got := make(chan error, 3)
	app := setupTestApp(Config{}, func(c *Conn) {
		require.NoError(t, c.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
		_, _, err := c.ReadMessage()
		got <- err
		got <- c.WriteMessage(TextMessage, []byte("late"))
		got <- c.WriteControl(PingMessage, nil, time.Now().Add(time.Second))
	})
	defer app.Shutdown()

	dialTestApp(t)
	err := receive(t, got)
	var ne interface{ Timeout() bool }
	require.ErrorAs(t, err, &ne)
	assert.True(t, ne.Timeout())
	require.ErrorIs(t, receive(t, got), os.ErrDeadlineExceeded)
	require.ErrorIs(t, receive(t, got), os.ErrDeadlineExceeded)
}

// The error a ping or pong handler returns is what the read returns.
func TestControlHandlerErrorEndsRead(t *testing.T) {
	for name, send := range map[string]func(*websocket.Conn) error{
		"ping": func(c *websocket.Conn) error {
			return c.WriteControl(websocket.PingMessage, []byte("p"), time.Now().Add(time.Second))
		},
		"pong": func(c *websocket.Conn) error {
			return c.WriteControl(websocket.PongMessage, []byte("p"), time.Now().Add(time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			errHandler := errors.New("handler refused")
			got := make(chan error, 1)
			data := make(chan string, 1)
			app := setupTestApp(Config{}, func(c *Conn) {
				h := func(appData string) error {
					data <- appData
					return errHandler
				}
				c.SetPingHandler(h)
				c.SetPongHandler(h)
				_, _, err := c.ReadMessage()
				got <- err
			})
			defer app.Shutdown()

			conn := dialTestApp(t)
			require.NoError(t, send(conn))
			assert.Equal(t, "p", receive(t, data))
			require.ErrorIs(t, receive(t, got), errHandler)
		})
	}
}

// The close handler runs once with the peer's code and text, and its error is
// what this and every later read returns.
func TestCloseHandlerSeesPeerClose(t *testing.T) {
	errHandler := errors.New("handler saw close")
	type closed struct {
		text string
		code int
	}
	seen := make(chan closed, 2)
	got := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		c.SetCloseHandler(func(code int, text string) error {
			seen <- closed{code: code, text: text}
			return errHandler
		})
		_, _, err := c.ReadMessage()
		_, _, again := c.ReadMessage()
		got <- errors.Join(err, again)
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4000, "bye"), time.Now().Add(time.Second)))
	assert.Equal(t, closed{code: 4000, text: "bye"}, receive(t, seen))
	err := receive(t, got)
	require.ErrorIs(t, err, errHandler)
	assert.Equal(t, errHandler.Error()+"\n"+errHandler.Error(), err.Error())
	assert.Empty(t, seen)
}

// A close handler that returns the result of its own reply leaves the peer's CloseError to the read.
func TestCloseHandlerRepliesItself(t *testing.T) {
	got := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		c.SetCloseHandler(func(code int, _ string) error {
			return c.WriteControl(CloseMessage, FormatCloseMessage(code, ""), time.Now().Add(time.Second))
		})
		_, _, err := c.ReadMessage()
		got <- err
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4000, ""), time.Now().Add(time.Second)))
	err := receive(t, got)
	assert.True(t, IsCloseError(err, 4000), "expected a 4000 close, got %v", err)
}

// Without SetReadLimit a message has no bound, as before, past the library's 4 MiB default.
func TestMessageAboveLibraryDefaultLimit(t *testing.T) {
	got := make(chan int, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		_, p, err := c.ReadMessage()
		assert.NoError(t, err)
		got <- len(p)
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, make([]byte, 5<<20)))
	assert.Equal(t, 5<<20, receive(t, got))
}

// A reader replaced by the next NextReader reports EOF instead of reading the next message.
func TestStaleReaderReturnsEOF(t *testing.T) {
	got := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		_, first, err := c.NextReader()
		require.NoError(t, err)
		_, second, err := c.NextReader()
		require.NoError(t, err)
		n, err := first.Read(make([]byte, 8))
		assert.Zero(t, n)
		assert.ErrorIs(t, err, io.EOF)
		p, err := io.ReadAll(second)
		assert.Equal(t, "second", string(p))
		got <- err
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("first")))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("second")))
	require.NoError(t, receive(t, got))
}

// WriteControl returns once the Close frame is out, however long the peer takes to read what comes before it, and
// without a deadline the peer may take as long to answer. The process may exit next, which closing the socket stands for.
func TestWriteControlSendsTheCloseFrame(t *testing.T) {
	const size = 6 << 20
	begun, answered := make(chan struct{}), make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		if c.Query("read") != "" {
			_ = c.WriteMessage(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""))
			_, _, err := c.ReadMessage()
			answered <- err
			return
		}
		go func() { _ = c.WriteMessage(BinaryMessage, make([]byte, size)) }()
		<-begun
		_ = c.WriteControl(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""), time.Time{})
		_ = c.NetConn().Close()
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.NetConn().(*net.TCPConn).SetReadBuffer(64<<10))
	late, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message?read=1", nil)
	require.NoError(t, err)
	defer late.Close()
	_, r, err := conn.NextReader()
	require.NoError(t, err)
	close(begun)
	time.Sleep(5500 * time.Millisecond) // the library gives both five seconds

	p, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Len(t, p, size)
	_, _, err = conn.ReadMessage()
	assert.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "expected a 1000 close, got %v", err)

	_, _, err = late.ReadMessage() // answers the frame
	assert.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "expected a 1000 close, got %v", err)
	assert.True(t, IsCloseError(receive(t, answered), CloseNormalClosure), "the answer was not waited for")
}

// pipeListener hands out the server ends of pipes, whose writes block until the peer reads.
type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) { return <-l, nil }
func (pipeListener) Close() error                { return nil }
func (pipeListener) Addr() net.Addr              { return &net.TCPAddr{} }

// writingConn writes before each read once it is on, as a TLS connection does to answer a key update.
type writingConn struct {
	net.Conn
	on atomic.Bool
}

func (c *writingConn) Read(p []byte) (int, error) {
	if c.on.Load() {
		if _, err := c.Write([]byte{0x8a, 0}); err != nil { // an empty Pong
			return 0, err
		}
	}
	return c.Conn.Read(p)
}

// A read deadline also ends a read that is stuck in a write, because the peer has stopped reading.
func TestReadDeadlineEndsAReadStuckInAWrite(t *testing.T) {
	got := make(chan error, 1)
	app := fiber.New()
	app.Get("/", New(func(c *Conn) {
		c.NetConn().(*writingConn).on.Store(true)
		_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		_, _, err := c.ReadMessage()
		got <- err
	}))
	dialPipe(t, app) // reads nothing
	err := receive(t, got)
	assert.True(t, isTimeout(err), "expected a timeout, got %v", err)
}

func dialPipe(t *testing.T, app *fiber.App) *websocket.Conn {
	t.Helper()
	ln := make(pipeListener)
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	conn, _, err := (&websocket.Dialer{NetDial: func(_, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		ln <- &writingConn{Conn: server}
		return client, nil
	}}).Dial("ws://pipe/", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// Close closes the socket while the handler still runs, also one of a type the library does not know.
func TestCloseClosesAnySocket(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	app := fiber.New()
	app.Get("/", New(func(c *Conn) {
		_ = c.Close()
		<-release
	}))
	conn := dialPipe(t, app)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second)) // fails if the pipe is closed already
	_, err := conn.NetConn().Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

// ErrCloseSent does not tell a write that the peer ended the connection, or why. The event package asks for that.
func TestEndedByNamesTheCloseFrame(t *testing.T) {
	for code, end := range map[int]func(*websocket.Conn) error{
		4000: func(c *websocket.Conn) error {
			return c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(4000, ""))
		},
		CloseInvalidFramePayloadData: func(c *websocket.Conn) error {
			return c.WriteMessage(websocket.TextMessage, []byte{0xff})
		},
	} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			got := make(chan [2]error, 1)
			app := setupTestApp(Config{}, func(c *Conn) {
				_, _, _ = c.ReadMessage()
				err := c.WriteMessage(TextMessage, []byte("late"))
				got <- [2]error{err, wsconn.EndedBy(c.Conn, err)}
			})
			defer app.Shutdown()

			require.NoError(t, end(dialTestApp(t)))
			errs := receive(t, got)
			require.ErrorIs(t, errs[0], ErrCloseSent)
			require.True(t, IsCloseError(errs[1], code), "%v", errs[1])
		})
	}
}

// Reads fail once Close was called, also for messages that had already arrived.
func TestReadsFailAfterClose(t *testing.T) {
	text := clientFrame(TextMessage, []byte("text"))
	ping, pong := clientFrame(PingMessage, nil), clientFrame(PongMessage, nil)
	first, last := []byte{0x01, 0x80, 0, 0, 0, 0}, clientFrame(0, []byte("last")) // one message in two frames

	onPong := func(c *Conn) { c.SetPongHandler(func(string) error { return c.Close() }) }
	reads := map[string]func(c *Conn) ([]byte, error){
		"ReadMessage": func(c *Conn) ([]byte, error) {
			_, p, err := c.ReadMessage()
			return p, err
		},
		"NextReader": func(c *Conn) ([]byte, error) {
			_, r, err := c.NextReader()
			if err != nil {
				return nil, err
			}
			return io.ReadAll(r)
		},
		"JoinMessages": func(c *Conn) ([]byte, error) { return io.ReadAll(JoinMessages(c.Conn, "")) },
	}
	for _, tc := range []struct {
		name   string
		frames []byte
		close  func(c *Conn)
	}{
		{"behind the handshake", text, func(c *Conn) { _ = c.Close() }},
		{"read ahead", slices.Concat(text, text), func(c *Conn) {
			_, _, _ = c.ReadMessage()
			_ = c.Close()
		}},
		{"message behind a handler's Close", slices.Concat(pong, text), onPong},
		{"ping behind a handler's Close", slices.Concat(pong, ping), onPong},
		{"between two fragments", slices.Concat(first, pong, last), onPong},
	} {
		for name, read := range reads {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				readErr := make(chan error, 1)
				app := fiber.New()
				app.Get("/ws", New(func(c *Conn) {
					pinged := errors.New("the ping handler ran")
					c.SetPingHandler(func(string) error { return pinged })
					tc.close(c)
					p, err := read(c)
					assert.Empty(t, p)
					readErr <- err
				}))
				dialRaw(t, app, tc.frames...)
				require.ErrorIs(t, receive(t, readErr), net.ErrClosed)
			})
		}
	}
}

// Neither an unanswered Ping nor a NextWriter left open hides that the Close frame waits for a peer that is slow to read.
func TestStuckCloseFrameIsWaitedFor(t *testing.T) {
	for name, before := range map[string]func(*Conn){
		"unanswered ping": func(c *Conn) { _ = c.WriteControl(PingMessage, nil, time.Now().Add(10*time.Second)) },
		"open writer":     func(c *Conn) { _, _ = c.NextWriter(TextMessage) },
	} {
		t.Run(name, func(t *testing.T) {
			app := fiber.New()
			app.Get("/", New(func(c *Conn) {
				before(c)
				time.Sleep(50 * time.Millisecond)
				_ = c.WriteControl(CloseMessage, FormatCloseMessage(4001, ""), time.Now().Add(5*time.Second))
				_ = c.NetConn().Close()
			}))
			conn := dialPipe(t, app)
			conn.SetPingHandler(func(string) error { return nil })
			time.Sleep(200 * time.Millisecond)
			_, _, err := conn.ReadMessage()
			assert.True(t, websocket.IsCloseError(err, 4001), "expected a 4001 close, got %v", err)
		})
	}
}

// Writes after a Close frame was sent fail with ErrCloseSent, as in gorilla.
func TestWriteAfterCloseSent(t *testing.T) {
	got := make(chan [3]error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		first := c.WriteControl(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""), time.Now().Add(time.Second))
		again := c.WriteControl(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""), time.Now().Add(time.Second))
		_, _, _ = c.ReadMessage() // the reply
		got <- [3]error{first, again, c.WriteMessage(TextMessage, []byte("late"))}
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	_, _, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "got %v", err)
	errs := receive(t, got)
	require.NoError(t, errs[0])
	require.ErrorIs(t, errs[1], ErrCloseSent)
	require.ErrorIs(t, errs[2], ErrCloseSent)
}

// The library sends every Pong itself. One written elsewhere than in a ping handler, as by a separate
// writer goroutine, is skipped without an error, which would end that writer.
func TestPongOutsidePingHandlerIsSkipped(t *testing.T) {
	got := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		got <- c.WriteMessage(PongMessage, nil)
	})
	defer app.Shutdown()

	dialTestApp(t)
	require.NoError(t, receive(t, got))
}

// A ping handler's WriteControl of the Pong is a no-op; the peer still gets one Pong.
func TestPingHandlerPongIsSentOnce(t *testing.T) {
	handled := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		c.SetPingHandler(func(appData string) error {
			err := c.WriteControl(PongMessage, []byte(appData), time.Now().Add(time.Second))
			handled <- err
			return err
		})
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	pongs := make(chan string, 2)
	conn.SetPongHandler(func(appData string) error {
		pongs <- appData
		return nil
	})
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	require.NoError(t, conn.WriteControl(websocket.PingMessage, []byte("hi"), time.Now().Add(time.Second)))
	require.NoError(t, receive(t, handled))
	assert.Equal(t, "hi", receive(t, pongs))
	select {
	case p := <-pongs:
		t.Fatalf("a second pong %q", p)
	case <-time.After(100 * time.Millisecond):
	}
}

// NetConn returns the connection's socket.
func TestNetConnIsTheSocket(t *testing.T) {
	got := make(chan string, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		got <- c.NetConn().RemoteAddr().String()
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	assert.Equal(t, conn.LocalAddr().String(), receive(t, got))
}

// WriteMessage of a Ping is bounded by the write deadline, as in gorilla, so a
// handler that never reads still sends one per tick once the last one's
// deadline has passed.
func TestPingWithoutReaderIsBoundedByWriteDeadline(t *testing.T) {
	app := setupTestApp(Config{}, func(c *Conn) {
		for range 3 {
			_ = c.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
			if err := c.WriteMessage(PingMessage, nil); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(time.Second)
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	pings := make(chan struct{}, 3)
	conn.SetPingHandler(func(string) error {
		pings <- struct{}{}
		return nil
	})
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	for range 3 {
		receive(t, pings)
	}
}

func isTimeout(err error) bool {
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

// A NextWriter left open is closed by the next write, as in gorilla.
func TestUnclosedWriterIsClosedByNextWrite(t *testing.T) {
	got := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		w, err := c.NextWriter(TextMessage)
		require.NoError(t, err)
		_, err = w.Write([]byte("a"))
		require.NoError(t, err)
		got <- c.WriteMessage(TextMessage, []byte("b"))
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, receive(t, got))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	for _, want := range []string{"a", "b"} {
		_, p, err := conn.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, want, string(p))
	}
}

// A write deadline that passes while a NextWriter is open fails the
// connection; no later write waits for that writer.
func TestWriteDeadlinePassedWithWriterOpen(t *testing.T) {
	got := make(chan [3]error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		require.NoError(t, c.SetWriteDeadline(time.Now().Add(20*time.Millisecond)))
		w, err := c.NextWriter(TextMessage)
		require.NoError(t, err)
		time.Sleep(50 * time.Millisecond)
		_, werr := w.Write([]byte("a"))
		cerr := w.Close()
		require.NoError(t, c.SetWriteDeadline(time.Time{}))
		got <- [3]error{werr, cerr, c.WriteMessage(TextMessage, []byte("b"))}
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	errs := receive(t, got)
	for _, err := range errs {
		assert.True(t, isTimeout(err), "expected a timeout, got %v", err)
	}
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err := conn.ReadMessage()
	require.Error(t, err)
}

// Closing a NextWriter again, as a defer does, is an error but no write past the deadline.
func TestWriterClosedAgainAfterTheDeadline(t *testing.T) {
	got := make(chan [3]error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		require.NoError(t, c.SetWriteDeadline(time.Now().Add(50*time.Millisecond)))
		w, err := c.NextWriter(TextMessage)
		require.NoError(t, err)
		first := w.Close()
		time.Sleep(100 * time.Millisecond)
		again := w.Close()
		require.NoError(t, c.SetWriteDeadline(time.Time{}))
		got <- [3]error{first, again, c.WriteMessage(TextMessage, []byte("next"))}
	})
	defer app.Shutdown()

	dialTestApp(t)
	errs := receive(t, got)
	require.NoError(t, errs[0])
	require.Error(t, errs[1])
	require.NoError(t, errs[2])
}

// A read that the closing of a timed-out write ends reports the timeout.
func TestReadAfterWriteTimeoutReportsTheTimeout(t *testing.T) {
	read := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		go func() {
			_, _, err := c.ReadMessage()
			read <- err
		}()
		require.NoError(t, c.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))
		for c.WriteMessage(BinaryMessage, make([]byte, 1<<20)) == nil {
		}
		<-time.After(time.Second)
	})
	defer app.Shutdown()

	dialTestApp(t) // never reads, so the writes back up
	err := receive(t, read)
	assert.True(t, isTimeout(err), "expected a timeout, got %v", err)
}

// A Close frame the library cannot send is refused without marking the close
// as sent, so a valid one still goes out.
func TestInvalidCloseFrameIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		payload  []byte
		deadline time.Duration
	}{
		"code 1006":   {FormatCloseMessage(CloseAbnormalClosure, ""), time.Second},
		"code 5000":   {FormatCloseMessage(5000, ""), time.Second},
		"long reason": {FormatCloseMessage(CloseNormalClosure, strings.Repeat("x", 124)), time.Second},
		"past":        {FormatCloseMessage(CloseNormalClosure, ""), -time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			got := make(chan [2]error, 1)
			app := setupTestApp(Config{}, func(c *Conn) {
				first := c.WriteControl(CloseMessage, tc.payload, time.Now().Add(tc.deadline))
				second := c.WriteControl(CloseMessage, FormatCloseMessage(4002, ""), time.Now().Add(time.Second))
				got <- [2]error{first, second}
				_, _, _ = c.ReadMessage()
			})
			defer app.Shutdown()

			conn := dialTestApp(t)
			errs := receive(t, got)
			require.Error(t, errs[0])
			require.NoError(t, errs[1])
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, _, err := conn.ReadMessage()
			assert.True(t, websocket.IsCloseError(err, 4002), "expected a 4002 close, got %v", err)
		})
	}
}

// A write right after WriteControl of a Close frame fails with ErrCloseSent.
func TestWriteRightAfterCloseControl(t *testing.T) {
	got := make(chan [3]error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		require.NoError(t, c.WriteControl(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""), time.Now().Add(time.Second)))
		_, werr := c.NextWriter(TextMessage)
		got <- [3]error{c.WriteMessage(TextMessage, []byte("after")), werr, c.WriteControl(PingMessage, nil, time.Now().Add(time.Second))}
	})
	defer app.Shutdown()

	dialTestApp(t)
	errs := receive(t, got)
	require.ErrorIs(t, errs[0], ErrCloseSent)
	require.ErrorIs(t, errs[1], ErrCloseSent)
	require.ErrorIs(t, errs[2], ErrCloseSent)
}

// A peer that drops the connection without a Close frame neither runs the
// close handler nor makes writes report ErrCloseSent.
func TestPeerDropIsNotAClose(t *testing.T) {
	handled := make(chan struct{}, 1)
	got := make(chan [2]error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		c.SetCloseHandler(func(int, string) error {
			handled <- struct{}{}
			return nil
		})
		_, _, rerr := c.ReadMessage()
		got <- [2]error{rerr, c.WriteMessage(TextMessage, []byte("x"))}
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.UnderlyingConn().Close())
	errs := receive(t, got)
	require.Error(t, errs[0])
	require.Error(t, errs[1])
	assert.NotErrorIs(t, errs[1], ErrCloseSent)
	assert.Empty(t, handled)
}

// After the peer's Close frame, WriteControl fails with ErrCloseSent as writes do.
func TestWriteControlAfterPeerClose(t *testing.T) {
	got := make(chan [2]error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		_, _, _ = c.ReadMessage()
		got <- [2]error{
			c.WriteMessage(TextMessage, []byte("x")),
			c.WriteControl(PingMessage, nil, time.Now().Add(time.Second)),
		}
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
	errs := receive(t, got)
	require.ErrorIs(t, errs[0], ErrCloseSent)
	require.ErrorIs(t, errs[1], ErrCloseSent)
}

// A write started after its deadline fails and closes the connection.
func TestWriteAfterDeadlineClosesTheConnection(t *testing.T) {
	got := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		require.NoError(t, c.SetWriteDeadline(time.Now().Add(-time.Second)))
		got <- c.WriteMessage(TextMessage, []byte("late"))
		time.Sleep(2 * time.Second)
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	assert.True(t, isTimeout(receive(t, got)))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, err := conn.ReadMessage()
	require.Error(t, err)
	assert.False(t, isTimeout(err), "the connection stayed open: %v", err)
}

// A handler may return without closing. The connection is then closed once nothing refers to it, but not before.
func TestAbandonedConnectionIsClosed(t *testing.T) {
	kept := make(chan *Conn, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		if c.Query("keep") != "" {
			kept <- c
			return
		}
		// The peer answers neither, so both are still waiting when the handler is gone.
		_ = c.WriteControl(PingMessage, nil, time.Time{})
		_ = c.WriteControl(CloseMessage, nil, time.Time{})
		_ = c.SetReadDeadline(time.Now().Add(time.Hour))
		_ = c.SetWriteDeadline(time.Now().Add(time.Hour))
	})
	defer app.Shutdown()

	dropped := dialTestApp(t)
	conn, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message?keep=1", nil)
	require.NoError(t, err)
	defer conn.Close()
	c := receive(t, kept)

	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, dropped.NetConn())
		close(closed)
	}()
	require.Eventually(t, func() bool {
		runtime.GC()
		select {
		case <-closed:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, c.WriteMessage(TextMessage, []byte("still open")))
	_, p, err := conn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, "still open", string(p))
	require.NoError(t, c.Close())
}

// The Close that WriteControl starts reads on a goroutine without a recover, so no handler may run on it.
func TestControlHandlersOnlyRunForTheCallersReads(t *testing.T) {
	ran := make(chan string, 2)
	done := make(chan struct{})
	app := setupTestApp(Config{}, func(c *Conn) {
		defer c.Close()
		c.SetPingHandler(func(string) error { ran <- "ping"; return nil })
		c.SetPongHandler(func(string) error { ran <- "pong"; return nil })
		_ = c.WriteControl(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""), time.Now().Add(5*time.Second))
		<-done
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	got := make(chan string, 1)
	conn.SetPongHandler(func(p string) error { got <- p; return nil })
	conn.SetCloseHandler(func(int, string) error { return nil })
	require.NoError(t, conn.WriteMessage(websocket.PongMessage, nil))
	require.NoError(t, conn.WriteMessage(websocket.PingMessage, []byte("p")))
	_, _, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "%v", err)
	time.Sleep(50 * time.Millisecond)
	close(done)
	assert.Empty(t, ran)
}

// The library, and with a read limit the pool, reuse their buffers; what ReadMessage returned earlier stays as it was.
func TestReadMessageResultOutlivesTheNextRead(t *testing.T) {
	for _, limit := range []int64{0, 1024} {
		t.Run(fmt.Sprint("limit ", limit), func(t *testing.T) {
			got := make(chan [2]string, 1)
			app := setupTestApp(Config{}, func(c *Conn) {
				defer c.Close()
				c.SetReadLimit(limit)
				_, first, err := c.ReadMessage()
				require.NoError(t, err)
				_, second, err := c.ReadMessage()
				require.NoError(t, err)
				got <- [2]string{string(first), string(second)}
			})
			defer app.Shutdown()

			conn := dialTestApp(t)
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("first ")))
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("second")))
			require.Equal(t, [2]string{"first ", "second"}, receive(t, got))
		})
	}
}

func TestReadLimitCoversSkippedMessage(t *testing.T) {
	got := make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		defer c.Close()
		c.SetReadLimit(1024)
		_, _, err := c.NextReader()
		require.NoError(t, err)
		_, _, err = c.NextReader()
		got <- err
	})
	defer app.Shutdown()

	conn := dialTestApp(t)
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, make([]byte, 4096)))
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, nil))
	require.ErrorIs(t, receive(t, got), ErrReadLimit)
}

func TestRepeatedReadOfFailedConnectionPanics(t *testing.T) {
	got := make(chan any, 1)
	app := setupTestApp(Config{RecoverHandler: func(*Conn) { got <- recover() }}, func(c *Conn) {
		for range 10_000 {
			_, _, _ = c.ReadMessage()
		}
	})
	defer app.Shutdown()

	require.NoError(t, dialTestApp(t).Close())
	assert.NotNil(t, receive(t, got))
}

func TestCloseStuckBehindWriteClosesTheConnection(t *testing.T) {
	got, closed := make(chan error, 1), make(chan error, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		msg, writing := make([]byte, 64<<20), make(chan struct{})
		go func() {
			close(writing)
			got <- c.WriteMessage(BinaryMessage, msg)
		}()
		<-writing // allocating msg in the goroutine could outlast the sleep, and the Close frame go out first
		time.Sleep(100 * time.Millisecond)
		closed <- c.WriteControl(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""), time.Now().Add(100*time.Millisecond))
		time.Sleep(time.Second)
	})
	defer app.Shutdown()

	dialTestApp(t) // reads nothing
	require.Error(t, receive(t, got))
	require.ErrorIs(t, receive(t, closed), os.ErrDeadlineExceeded)
}

// clientFrame returns a masked frame of up to 125 bytes.
func clientFrame(op int, payload []byte) []byte {
	key := [4]byte{1, 2, 3, 4}
	f := append([]byte{0x80 | byte(op), 0x80 | byte(len(payload))}, key[:]...)
	for i, b := range payload {
		f = append(f, b^key[i&3])
	}
	return f
}

// upgradeRaw sends the handshake with behind in the same write and reads the response.
func upgradeRaw(t *testing.T, conn net.Conn, behind ...byte) *bufio.Reader {
	t.Helper()
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	req := []byte("GET /ws HTTP/1.1\r\nHost: localhost\r\n")
	for _, h := range handshakeRequestHeaders() {
		req = fmt.Appendf(req, "%s: %s\r\n", h[0], h[1])
	}
	_, err := conn.Write(slices.Concat(req, []byte("\r\n"), behind))
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	return br
}

func dialRaw(t *testing.T, app *fiber.App, behind ...byte) *bufio.Reader {
	t.Helper()
	conn, err := net.Dial("tcp", listenTestApp(t, app))
	require.NoError(t, err)
	return upgradeRaw(t, conn, behind...)
}

func TestRepeatedReadAfterReadLimitPanics(t *testing.T) {
	message := clientFrame(TextMessage, []byte(`"too long"`))
	for name, tc := range map[string]struct {
		limit  int64
		frames []byte
	}{
		"over the limit": {4, message},
		// A text frame that is to be continued, then a frame with an impossible length.
		"impossible length": {0, []byte{0x01, 0x81, 0, 0, 0, 0, '{', 0x80, 0xff, 0x80, 0, 0, 0, 0, 0, 0, 0}},
	} {
		t.Run(name, func(t *testing.T) {
			recovered := make(chan any, 1)
			app := fiber.New()
			app.Get("/ws", New(func(c *Conn) {
				c.SetReadLimit(tc.limit)
				var v any
				for range 2000 {
					_ = c.ReadJSON(&v) // a loop that takes any error for malformed JSON
				}
			}, Config{RecoverHandler: func(*Conn) { recovered <- recover() }}))
			dialRaw(t, app, tc.frames...)
			require.Equal(t, "websocket: repeated read on a failed connection", receive(t, recovered))
		})
	}
}

func TestCloseInCloseHandlerKeepsTheCloseError(t *testing.T) {
	readErr := make(chan error, 1)
	app := fiber.New()
	app.Get("/ws", New(func(c *Conn) {
		c.SetCloseHandler(func(int, string) error { return c.Close() })
		_, _, err := c.ReadMessage()
		readErr <- err
	}))
	dialRaw(t, app, clientFrame(CloseMessage, FormatCloseMessage(CloseGoingAway, ""))...)
	err := receive(t, readErr)
	require.True(t, IsCloseError(err, CloseGoingAway), "%v", err)
}

func TestConnIsClosedAfterAFailedRead(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // the collector would close it as well

	echo := func(c *Conn) {
		for {
			mt, p, err := c.ReadMessage()
			if err != nil {
				return
			}
			_ = c.WriteMessage(mt, p)
		}
	}
	closing := clientFrame(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""))
	message := slices.Concat(clientFrame(TextMessage, []byte("hi")), closing)
	unfinished := slices.Concat([]byte{0x01, 0x80, 0, 0, 0, 0}, closing)
	for name, tc := range map[string]struct {
		handler func(*Conn)
		frames  []byte
		want    string
	}{
		"handler reads":      {echo, message, "\x81\x02hi\x88\x02\x03\xe8"},
		"goroutine reads on": {func(c *Conn) { go echo(c) }, message, "\x81\x02hi\x88\x02\x03\xe8"},
		"within ReadMessage": {echo, unfinished, "\x88\x02\x03\xe8"},
		"within a message of NextReader": {func(c *Conn) {
			_, r, _ := c.NextReader()
			_, _ = io.ReadAll(r)
		}, unfinished, "\x88\x02\x03\xe8"},
		"over the read limit": {func(c *Conn) {
			c.SetReadLimit(1)
			echo(c)
		}, clientFrame(TextMessage, []byte("hi")), "\x88\x02\x03\xf1"},
	} {
		t.Run(name, func(t *testing.T) {
			app := fiber.New()
			app.Get("/ws", New(tc.handler))
			rest, err := io.ReadAll(dialRaw(t, app, tc.frames...))
			require.NoError(t, err, "the connection stays open")
			assert.Equal(t, tc.want, string(rest))
		})
	}
}

// On TLS a read can write, so nothing may read for the peer before the handler runs.
func TestHandlerStartsWithoutAReadFirst(t *testing.T) {
	started := make(chan struct{})
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		c.RequestCtx().Conn().(*writingConn).on.Store(true)
		return c.Next()
	}, New(func(*Conn) { close(started) }))
	dialPipe(t, app) // reads nothing after the 101
	receive(t, started)
}

func TestCloseOnTLSDoesNotWaitForThePeer(t *testing.T) {
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	took := make(chan time.Duration, 1)
	app := fiber.New()
	app.Get("/ws", New(func(c *Conn) {
		start := time.Now()
		_ = c.Close()
		took <- time.Since(start)
	}))
	ln := make(pipeListener)
	go func() {
		_ = app.Listener(tls.NewListener(ln, &tls.Config{Certificates: cert.TLS.Certificates}), fiber.ListenConfig{DisableStartupMessage: true})
	}()
	client, server := net.Pipe() // unbuffered, so a write waits for the peer
	ln <- server
	upgradeRaw(t, tls.Client(client, &tls.Config{InsecureSkipVerify: true})) // reads nothing after the 101
	require.Less(t, receive(t, took), 2*time.Second)
}

func TestPipelinedEcho(t *testing.T) {
	app := setupTestApp(Config{HandshakeTimeout: time.Second}, echoHandler)
	defer app.Shutdown()

	conn := dialTestApp(t)

	// Sixteen frames in one write, as a pipelining peer sends them.
	const frames = 16
	var burst []byte
	for i := range frames {
		burst = append(burst, clientFrame(websocket.TextMessage, fmt.Appendf(nil, "frame-%02d", i))...)
	}
	_, err := conn.NetConn().Write(burst)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	for i := range frames {
		mt, p, err := conn.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, websocket.TextMessage, mt)
		assert.Equal(t, fmt.Sprintf("frame-%02d", i), string(p))
	}
}
