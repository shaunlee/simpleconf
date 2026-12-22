package tcpapi

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shaunlee/simpleconf/internal/auth"
	"github.com/shaunlee/simpleconf/internal/cluster"
	"github.com/shaunlee/simpleconf/internal/db"
)

// authTimeout is how long a client has to finish the TLS handshake and
// authenticate. Tests shorten it.
var authTimeout = 10 * time.Second

type Server struct {
	// Set before Listen. A nil Auth allows everything; a nil TLS means
	// plain TCP.
	Auth *auth.Auth
	TLS  *tls.Config

	done     chan struct{} // closed by Shutdown, to end watches
	stop     sync.Once
	wg       sync.WaitGroup
	exit     atomic.Bool
	mu       sync.Mutex
	listener *net.TCPListener
	conns    map[net.Conn]struct{}
}

func New() *Server {
	return &Server{done: make(chan struct{}), conns: map[net.Conn]struct{}{}}
}

func (p *Server) Listen(addr string) error {
	// "tcp" rather than "tcp4" so a wildcard address listens on both stacks:
	// localhost resolves to ::1 first on plenty of systems.
	raddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return err
	}
	lc, err := net.ListenTCP("tcp", raddr)
	if err != nil {
		return err
	}

	p.mu.Lock()
	p.listener = lc
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.listener = nil
		p.mu.Unlock()
		lc.Close()
	}()

	for !p.exit.Load() {
		conn, err := lc.AcceptTCP()
		if err != nil {
			if p.exit.Load() {
				break
			}
			return err
		}
		// Keepalive only speeds up noticing a dead peer; serve without it.
		_ = conn.SetKeepAlive(true)
		_ = conn.SetKeepAlivePeriod(10 * time.Second)
		if !p.track(conn) {
			_ = conn.Close()
			break
		}
		if p.TLS != nil {
			go p.serve(conn, tls.Server(conn, p.TLS))
		} else {
			go p.serve(conn, conn)
		}
	}
	p.wg.Wait()
	return nil
}

// track counts conn as open, unless the server is shutting down.
func (p *Server) track(conn net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exit.Load() {
		return false
	}
	p.wg.Add(1)
	p.conns[conn] = struct{}{}
	return true
}

// serve handles a tracked connection. conn is raw, or TLS over it.
func (p *Server) serve(raw, conn net.Conn) {
	defer func() {
		p.mu.Lock()
		delete(p.conns, raw)
		p.mu.Unlock()
	}()
	p.handle(conn)
}

// shutdownTimeout bounds the wait for commands in progress.
const shutdownTimeout = 5 * time.Second

// Shutdown finishes the commands being executed and takes no more, so that
// no write is acknowledged once the caller goes on to close the db.
func (p *Server) Shutdown() {
	p.mu.Lock()
	p.exit.Store(true)
	p.stop.Do(func() { close(p.done) })
	if p.listener != nil {
		p.listener.Close()
	}
	// Ends the reads that wait for a command. Its handler then sees exit.
	for c := range p.conns {
		_ = c.SetReadDeadline(time.Now())
	}
	p.mu.Unlock()

	idle := make(chan struct{})
	go func() { p.wg.Wait(); close(idle) }()
	select {
	case <-idle:
	case <-time.After(shutdownTimeout):
		log.Println("tcp shutdown: gave up waiting for clients that do not read their replies")
	}
}

func (p *Server) handle(conn net.Conn) {
	defer p.wg.Done()
	defer conn.Close()
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	if !p.handshake(conn) {
		return
	}
	grant := auth.Full
	if p.Auth != nil {
		if grant = p.authenticate(conn, reader, writer); grant == nil {
			writer.Flush()
			return
		}
	}
	for !p.exit.Load() {
		l, err := readlineFlush(reader, writer)
		if err != nil {
			break
		}
		if len(l) == 0 {
			continue
		}
		switch l[0] {
		case '=':
			if key := string(l[1:]); !grant.CanRead(key) {
				err = writeDenied(writer)
			} else if rerr := cluster.CheckReady(); rerr != nil {
				err = writeResult(writer, rerr)
			} else {
				err = writeBulk(writer, db.Get(key))
			}
		case '+':
			if len(l) == 1 {
				err = writelines(writer, "-ERR the key path is required\n")
			} else if nl, rerr := readlineFlush(reader, writer); rerr != nil {
				err = rerr
			} else if key := string(l[1:]); !grant.CanWrite(key) {
				err = writeDenied(writer)
			} else {
				err = writeResult(writer, cluster.ApplySetRaw(key, nl))
			}
		case '-':
			if len(l) == 1 {
				err = writelines(writer, "-ERR the key path is required\n")
			} else if key := string(l[1:]); !grant.CanWrite(key) {
				err = writeDenied(writer)
			} else {
				err = writeResult(writer, cluster.ApplyDelete(key))
			}
		case '<':
			if len(l) == 1 {
				err = writelines(writer, "-ERR the source key path is required\n")
			} else if nl, rerr := readlineFlush(reader, writer); rerr != nil {
				err = rerr
			} else if len(nl) <= 1 || nl[0] != '>' {
				err = writelines(writer, "-ERR the target key path is required\n")
			} else if from, to := string(l[1:]), string(nl[1:]); !grant.CanClone(from, to) {
				err = writeDenied(writer)
			} else {
				err = writeResult(writer, cluster.ApplyClone(from, to))
			}
		case '*':
			if !grant.CanWrite("") {
				err = writeDenied(writer)
			} else {
				err = writeResult(writer, cluster.ApplyVacuum())
			}
		case '~':
			key := string(l[1:])
			if !grant.CanRead(key) {
				err = writeDenied(writer)
				break
			}
			if rerr := cluster.CheckReady(); rerr != nil {
				err = writeResult(writer, rerr)
				break
			}
			w, werr := db.Watch(key)
			if werr != nil {
				err = writeResult(writer, werr)
				break
			}
			p.watch(conn, reader, writer, w)
			return
		case 'a', 'A':
			token, ok := authCommand(l)
			if !ok {
				err = writelines(writer, "-ERR unknown command\n")
			} else if p.Auth == nil {
				err = writelines(writer, "-ERR authentication is not enabled\n")
			} else if g := p.Auth.Lookup(token); g == nil {
				writer.WriteString("-ERR invalid token\n")
				writer.Flush()
				return
			} else {
				grant = g
				err = writelines(writer, "+OK\n")
			}
		case 'p', 'P':
			if bytes.EqualFold(l, []byte("PING")) {
				err = writelines(writer, "+PONG\n")
				break
			}
			fallthrough
		default:
			err = writelines(writer, "-ERR unknown command\n")
		}
		if err != nil {
			break
		}
	}
	writer.Flush()
}

// handshake completes TLS, if conn speaks it, within authTimeout.
func (p *Server) handshake(conn net.Conn) bool {
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return true
	}
	_ = conn.SetDeadline(time.Now().Add(authTimeout))
	if tc.Handshake() != nil {
		return false
	}
	return conn.SetDeadline(time.Time{}) == nil
}

// authenticate reads commands until AUTH succeeds, and returns nil if the
// connection should be closed: after anything but AUTH and PING, a wrong
// token, a line too long to be either, or authTimeout.
func (p *Server) authenticate(conn net.Conn, reader *bufio.Reader, writer *bufio.Writer) *auth.Grant {
	_ = conn.SetReadDeadline(time.Now().Add(authTimeout))
	for !p.exit.Load() {
		if !hasBufferedLine(reader) && writer.Flush() != nil {
			return nil
		}
		// ReadSlice fails once the buffer is full, so a client that has not
		// authenticated cannot make the server hold more than that.
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return nil
		}
		l := bytes.TrimSpace(line)
		if len(l) == 0 {
			continue
		}
		if bytes.EqualFold(l, []byte("PING")) {
			writer.WriteString("+PONG\n")
			continue
		}
		token, ok := authCommand(l)
		if !ok {
			writer.WriteString("-ERR authentication required\n")
			return nil
		}
		g := p.Auth.Lookup(token)
		if g == nil {
			writer.WriteString("-ERR invalid token\n")
			return nil
		}
		if writelines(writer, "+OK\n") != nil || conn.SetReadDeadline(time.Time{}) != nil {
			return nil
		}
		return g
	}
	return nil
}

// authCommand returns the token of an "AUTH <token>" line.
func authCommand(l []byte) (token string, ok bool) {
	name, arg, _ := strings.Cut(string(l), " ")
	return strings.TrimSpace(arg), strings.EqualFold(name, "AUTH")
}

// watchWriteTimeout bounds one write to a watching client, so that one that
// stopped reading does not hold its connection for ever.
const watchWriteTimeout = 10 * time.Second

// watch sends the value at once and again after each change. It has the
// connection to itself until the client closes it or sends anything more.
func (p *Server) watch(conn net.Conn, reader *bufio.Reader, writer *bufio.Writer, w *db.Watcher) {
	defer w.Close()
	gone := make(chan struct{})
	go func() {
		_, _ = reader.ReadByte()
		close(gone)
	}()
	for {
		select {
		case <-p.done:
			return
		case <-gone:
			return
		case <-w.C:
		}
		val, changed := w.Value()
		if !changed {
			continue
		}
		_ = conn.SetWriteDeadline(time.Now().Add(watchWriteTimeout))
		if writeBulk(writer, val) != nil || writer.Flush() != nil {
			return
		}
	}
}

func writeDenied(writer *bufio.Writer) error {
	return writelines(writer, "-ERR permission denied\n")
}

// writeResult replies to a write command: +OK on success, the leader's
// address when this node is a follower, or the error otherwise.
func writeResult(writer *bufio.Writer, err error) error {
	if err == nil {
		return writelines(writer, "+OK\n")
	}
	if nl, ok := cluster.AsNotLeader(err); ok {
		return writelines(writer, fmt.Sprintf("-ERR not leader %s\n", nl.LeaderHTTPAddr))
	}
	return writelines(writer, fmt.Sprintf("-ERR %s\n", err.Error()))
}

// readlineFlush flushes pending output before a read that would have to wait
// on the socket. Flushing here instead of after every command lets a pipelining
// client collect many replies per write syscall; a ping-pong client is
// unaffected, since it never has a further command buffered.
func readlineFlush(reader *bufio.Reader, writer *bufio.Writer) ([]byte, error) {
	if !hasBufferedLine(reader) {
		if err := writer.Flush(); err != nil {
			return nil, err
		}
	}
	return readline(reader)
}

func hasBufferedLine(reader *bufio.Reader) bool {
	n := reader.Buffered()
	if n == 0 {
		return false
	}
	b, err := reader.Peek(n)
	return err == nil && bytes.IndexByte(b, '\n') >= 0
}

func readline(reader *bufio.Reader) ([]byte, error) {
	if line, err := reader.ReadBytes('\n'); err != nil {
		return nil, err
	} else {
		return bytes.TrimSpace(line), nil
	}
}

// writeBulk writes a "$<len>\n<val>\n" reply without going through fmt,
// which dominated the cost of a GET.
func writeBulk(writer *bufio.Writer, val string) error {
	var n [20]byte
	writer.WriteByte('$')
	writer.Write(strconv.AppendInt(n[:0], int64(len(val)), 10))
	writer.WriteByte('\n')
	writer.WriteString(val)
	return writer.WriteByte('\n')
}

func writelines(writer *bufio.Writer, lines ...string) error {
	for _, l := range lines {
		if _, err := writer.WriteString(l); err != nil {
			return err
		}
	}
	return nil
}
