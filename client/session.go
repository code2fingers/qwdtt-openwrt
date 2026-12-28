package main

import (
	"context"
	"crypto/cipher"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cbeuw/connutil"
	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/selfsign"
	"github.com/pion/logging"
	"github.com/pion/stun/v3"
	"github.com/pion/transport/v4/stdnet"
	"github.com/pion/turn/v5"
)

const (
	workerSendBuf = 128
	// How often a silent session wakes up, rather than how long one may stay
	// silent: the Reader re-arms it on expiry instead of acting on it. What
	// notices a tunnel that has stopped delivering is the watch in netifd.go.
	sessionReadTimeout = 30 * time.Minute
	readBufSize        = 1600
	socketBufSize      = 625 * 1024
	keepaliveByte      = 0xFF // keepalive marker (DTLS-level or a direct obfs frame)
	// Keeps the TURN permission and the NAT mapping warm on each of the
	// session's relay sockets. It is not a liveness check and cannot be made
	// into one: nothing answers it. Measured on a router, all that comes back
	// on an idle tunnel is the relay's own STUN binding response.
	keepaliveInterval = 10 * time.Second
	// A random length rather than a fixed one, because a constant size at a
	// constant interval is an easy pattern for DPI; 25 to 44 bytes passes for
	// the silence between words of an OPUS call. The second is a range added
	// on top of the first, not a ceiling of its own.
	keepaliveMinSize   = 25
	keepaliveSizeRange = 20
)

// obfsDirectConn is a net.Conn over the TURN relay WITHOUT DTLS.
//
// RTP-obfs (ChaCha20-Poly1305/AES-GCM AEAD, obfs.go) already gives every
// packet full encryption and authentication. DTLS on top of it was pure
// overhead: a self-signed certificate with InsecureSkipVerify added no real
// protection, while doubling the AEAD work per packet and requiring a
// separate handshake (see handshakeSem) for each of the 9 worker sessions.
// Used only when tp.NoDTLS=true AND useWrap=true (otherwise there is no
// encryption here at all - and then DTLS is mandatory, see the branch below).
type obfsDirectConn struct {
	relay      net.PacketConn
	peer       net.Addr
	aead       cipher.AEAD
	key        []byte
	cfg        *ObfsConfig
	writeState *ObfsState
}

func (c *obfsDirectConn) Read(b []byte) (int, error) {
	wire := make([]byte, len(b)+128) // RTP header + AEAD tag + padding
	for {
		n, _, err := c.relay.ReadFrom(wire)
		if err != nil {
			return 0, err
		}
		if !obfsIsRTPPacket(wire[:n]) {
			continue
		}
		m, unwrapErr := obfsUnwrapPacket(c.aead, wire[:n], b)
		if unwrapErr != nil {
			continue
		}
		c.writeState.follow(wire[:n], c.cfg, c.key, "[DIRECT]")
		return m, nil
	}
}

func (c *obfsDirectConn) Write(b []byte) (int, error) {
	wrapped, err := obfsWrapPacket(c.aead, b, c.cfg, c.writeState)
	if err != nil {
		return 0, err
	}
	if _, err := c.relay.WriteTo(wrapped, c.peer); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *obfsDirectConn) Close() error                       { return nil }
func (c *obfsDirectConn) LocalAddr() net.Addr                { return c.relay.LocalAddr() }
func (c *obfsDirectConn) RemoteAddr() net.Addr               { return c.peer }
func (c *obfsDirectConn) SetDeadline(t time.Time) error      { return c.relay.SetDeadline(t) }
func (c *obfsDirectConn) SetReadDeadline(t time.Time) error  { return c.relay.SetReadDeadline(t) }
func (c *obfsDirectConn) SetWriteDeadline(t time.Time) error { return c.relay.SetWriteDeadline(t) }

// Handshake semaphore: limit to 3 concurrent DTLS handshakes
var handshakeSem = make(chan struct{}, 3)

// Everything pion has to say below a warning is dropped, and warnings and
// errors are kept.
//
// All of it used to be dropped. pion refreshes the TURN allocation and its
// permissions on a timer of its own, and when the relay refuses a refresh
// that is where it says so - the allocation then lapses, inbound traffic
// stops, and nothing on this side raises a thing because outbound still
// works and the session never errors. A tunnel dying that way is the fault
// this client has been chasing, and the one report of it was going in the
// bin.
//
// Rare by construction: pion logs its ordinary business at info and below.
type pionLoggerFactory struct {
	refused func(reason string) // nil outside a session
}

func (f pionLoggerFactory) NewLogger(scope string) logging.LeveledLogger {
	return &pionLogger{scope: scope, refused: f.refused}
}

type pionLogger struct {
	scope   string
	refused func(reason string)
}

func (l *pionLogger) Trace(string)          {}
func (l *pionLogger) Tracef(string, ...any) {}
func (l *pionLogger) Debug(string)          {}
func (l *pionLogger) Debugf(string, ...any) {}
func (l *pionLogger) Info(string)           {}
func (l *pionLogger) Infof(string, ...any)  {}
func (l *pionLogger) Warn(msg string)       { log.Printf("[PION %s] %s", l.scope, msg) }
func (l *pionLogger) Error(msg string)      { log.Printf("[PION %s] %s", l.scope, msg) }
func (l *pionLogger) Warnf(f string, a ...any) {
	log.Printf("[PION %s] "+f, append([]any{l.scope}, a...)...)
	if l.refused != nil && relayRefusedRefresh(f, a) {
		l.refused(fmt.Sprintf(f, a...))
	}
}

// Whether the relay has refused to keep this allocation's permission or channel
// binding. pion carries on sending regardless, and VK discards what it sends: the
// session still receives, but its upload is gone. Said only in pion's log, so
// read from there; a lost transaction is not a refusal and is left to pion.
func relayRefusedRefresh(format string, args []any) bool {
	switch format {
	case "Failed to refresh permissions: %s":
		err, _ := args[0].(error)
		return stunErrorCode(err) != 0
	case "ChannelBind returned 400 for saved binding %s on channel %d; keeping binding ready":
		return true
	}
	return false
}

func (l *pionLogger) Errorf(f string, a ...any) {
	log.Printf("[PION %s] "+f, append([]any{l.scope}, a...)...)
}

// connectedUDPConn wraps a connected UDP socket as a PacketConn
type connectedUDPConn struct{ *net.UDPConn }

func (c *connectedUDPConn) WriteTo(p []byte, _ net.Addr) (int, error) { return c.Write(p) }

// The STUN error code behind a failed TURN request, or 0 when the failure
// was not an error response from the relay at all.
//
// Read from the typed error pion returns rather than looked for in its text.
// "401" and "486" are also three consecutive digits of an ephemeral port, and
// a plain timeout on port 54011 used to count as an authentication failure -
// which invalidated the credential cache and cost a fresh VK fetch, on the
// shared app credentials VK rate-limits, over a packet that was merely lost.
func stunErrorCode(err error) stun.ErrorCode {
	var turnErr *stun.TurnError
	if errors.As(err, &turnErr) {
		return turnErr.ErrorCodeAttr.Code
	}
	return 0
}

// Whether the relay refused for quota. Its own code, not its text: 486 is
// three digits an ephemeral port can contain, and a timeout read as quota put
// the retry on the 30-60s quota delay instead of the usual 5-15s.
func isQuotaRefusal(err error) bool {
	if err == nil {
		return false
	}
	return stunErrorCode(err) == stun.CodeAllocQuotaReached ||
		strings.Contains(err.Error(), "Quota")
}

// dialTURNConn opens a socket to the TURN server and wraps it in the
// net.PacketConn that turn.ClientConfig.Conn expects. UDP by default (as
// before). If tcp=true, it opens an ordinary TCP connection and wraps it
// with turn.NewSTUNConn - a regular, documented pion/turn feature (see
// examples/turn-client/tcp), not a hand-rolled protocol: NewSTUNConn parses
// the STUN/ChannelData framing over streaming TCP itself. Needed on networks
// (seen on Rostelecom) where UDP to the TURN relay is throttled/dropped
// while TCP to the same relay gets through - compare
// github.com/anton48/vk-turn-proxy-ios, which reaches the same VK/OK TURN
// infrastructure (calls.okcdn.ru) over TCP by default.
func dialTURNConn(turnAddr string, tcp bool) (net.PacketConn, io.Closer, error) {
	if !tcp {
		resolved, err := net.ResolveUDPAddr("udp", turnAddr)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving TURN: %w", err)
		}
		c, err := net.DialUDP("udp", nil, resolved)
		if err != nil {
			return nil, nil, fmt.Errorf("connecting to TURN over UDP: %w", err)
		}
		_ = c.SetReadBuffer(socketBufSize)
		_ = c.SetWriteBuffer(socketBufSize)
		return &connectedUDPConn{c}, c, nil
	}

	d := net.Dialer{Timeout: 10 * time.Second}
	c, err := d.Dial("tcp", turnAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to TURN over TCP: %w", err)
	}
	return turn.NewSTUNConn(c), c, nil
}

func RunSession(
	ctx context.Context,
	tp *TurnParams,
	peer *net.UDPAddr,
	d *Dispatcher,
	localPort string,
	getConfig bool,
	configCh chan<- string,
	sessionID int,
	creds *Credentials,
	deviceID, password string,
	stats *Stats,
	allocateGate <-chan time.Time,
) (bool, error) {
	configDelivered := false
	// The error that made this session's socket unusable. Written by
	// Writer/Reader, read at the end of RunSession. A pointer rather than an
	// atomic.Value, which panics when the two store different error types.
	var stalePathErr atomic.Pointer[error]
	var firstWrapUp uint32
	var firstWrapDown uint32
	var firstWireWrite uint32
	sendLimiter := tunnelSendLimiter
	var firstWireRead uint32

	if len(creds.TurnURLs) == 0 {
		return false, fmt.Errorf("no TURN URL in the credentials")
	}
	selectedURL := creds.TurnURLs[sessionID%len(creds.TurnURLs)]

	urlhost, urlport, err := net.SplitHostPort(selectedURL)
	if err != nil {
		return false, fmt.Errorf("parsing TURN URL %q: %w", selectedURL, err)
	}
	if tp.Host != "" {
		urlhost = tp.Host
	}
	if tp.Port != "" {
		urlport = tp.Port
	}
	turnAddr := net.JoinHostPort(urlhost, urlport)

	turnConn, turnConnCloser, err := dialTURNConn(turnAddr, tp.TCPTransport)
	if err != nil {
		return false, err
	}
	defer turnConnCloser.Close()

	reportNetifdRelay(turnAddr, 1)
	defer reportNetifdRelay(turnAddr, -1)

	if tp.TCPTransport {
		log.Printf("[SESSION #%d] TURN TCP (%s)", sessionID, turnAddr)
	} else {
		log.Printf("[SESSION #%d] TURN UDP (%s)", sessionID, turnAddr)
	}

	// RequestedAddressFamily
	var addrFamily turn.RequestedAddressFamily
	if peer.IP.To4() != nil {
		addrFamily = turn.RequestedAddressFamilyIPv4
	} else {
		addrFamily = turn.RequestedAddressFamilyIPv6
	}

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	var refusal atomic.Pointer[string]
	refused := func(reason string) {
		if refusal.CompareAndSwap(nil, &reason) {
			sessCancel()
		}
	}

	// Pion's default stdnet.NewNet enumerates network interfaces through
	// NETLINK_ROUTE. Some Huawei/Honor ROMs deny that operation to apps.
	// The zero-value stdnet.Net provides everything this UDP client uses
	// without performing the unnecessary interface enumeration.
	tc, err := turn.NewClient(&turn.ClientConfig{
		STUNServerAddr:         turnAddr,
		TURNServerAddr:         turnAddr,
		Conn:                   turnConn,
		Net:                    new(stdnet.Net),
		Username:               creds.User,
		Password:               creds.Pass,
		RequestedAddressFamily: addrFamily,
		LoggerFactory:          pionLoggerFactory{refused: refused},
	})
	if err != nil {
		return false, fmt.Errorf("TURN client: %w", err)
	}
	defer tc.Close()

	if err = tc.Listen(); err != nil {
		return false, fmt.Errorf("TURN Listen: %w", err)
	}

	// A global rate limit on the moment of TURN Allocate itself (not just on
	// the start of the worker goroutine, see workerDelay in group.go) - no more
	// than one new TURN allocation per tick across the whole group, no matter
	// how many workers are ready to make one. Without this the start stagger
	// does not save us: on an unstable network (Allocate retries/delays) several
	// workers still overlap and together burn through the VK quota (error 486)
	// faster than they should. free-turn-proxy uses the same trick
	// (internal/proxy/udprelay/loop.go, one shared 200ms ticker).
	if allocateGate != nil {
		select {
		case <-allocateGate:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}

	relay, err := tc.Allocate()
	if err != nil {
		if isAuthError(err) {
			handleAuthError(creds.CacheStreamID)
		}
		if isQuotaRefusal(err) {
			return false, fmt.Errorf("TURN quota: %w", err)
		}
		return false, fmt.Errorf("TURN Allocate: %w", err)
	}
	defer relay.Close()

	// Reset error count on successful allocation
	getStreamCache(creds.CacheStreamID).errorCount.Store(0)

	log.Printf("[SESSION #%d] Relay: %s", sessionID, relay.LocalAddr())

	// Keepalive goroutine (TURN binding request)
	var sessionWg sync.WaitGroup
	sessionWg.Add(1)
	go func() {
		defer sessionWg.Done()
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-t.C:
				tc.SendBindingRequest()
			}
		}
	}()

	useWrap := tp.WrapAEAD != nil

	var activeConn net.Conn
	var relayWg sync.WaitGroup

	if useWrap && (tp.NoDTLS || tp.RawMode) {
		// ─── Direct mode: RTP-obfs AEAD straight over the TURN relay, no DTLS ───
		obfsCfg := NewObfsConfig(tp.ObfsMode)
		obfsWriteState := NewObfsState()
		obfsWriteState.OfferExtension()
		activeConn = &obfsDirectConn{
			relay:      relay,
			peer:       peer,
			aead:       tp.WrapAEAD,
			key:        tp.WrapKey,
			cfg:        obfsCfg,
			writeState: obfsWriteState,
		}
		log.Printf("[WORKER #%d] [DIRECT] No DTLS, RTP-obfs AEAD only ✓", sessionID)
	} else {
		// ─── Classic mode: DTLS over RTP-obfs (backwards compatibility) ───
		pipeA, pipeB := connutil.AsyncPacketPipe()
		defer pipeA.Close()
		defer pipeB.Close()

		var dtlsObfsCfg *ObfsConfig
		var obfsWriteState *ObfsState
		if useWrap {
			dtlsObfsCfg = NewObfsConfig(tp.ObfsMode)
			obfsWriteState = NewObfsState()
			obfsWriteState.OfferExtension()
		}

		relayWg.Add(2)
		stopRelay := context.AfterFunc(sessCtx, func() {
			_ = relay.SetDeadline(time.Now())
			_ = pipeA.SetDeadline(time.Now())
		})
		defer stopRelay()

		// relay → pipeA (UNWRAP: strip RTP header + decrypt)
		go func() {
			defer relayWg.Done()
			defer sessCancel()
			// Max incoming: RTP header + AEAD tag (16) + padding.
			readBufLen := readBufSize + 128
			buf := make([]byte, readBufLen)
			who := fmt.Sprintf("[SESSION #%d]", sessionID)
			plain := make([]byte, readBufSize)
			for {
				n, _, readErr := relay.ReadFrom(buf)
				if readErr != nil {
					return
				}
				payload := buf[:n]
				if useWrap {
					if !obfsIsRTPPacket(payload) {
						log.Printf("[SESSION #%d] OBFS unwrap: unexpected packet (n=%d)", sessionID, n)
						continue
					}
					m, wrapErr := obfsUnwrapPacket(tp.WrapAEAD, payload, plain)
					if wrapErr != nil {
						log.Printf("[SESSION #%d] OBFS unwrap: %v (n=%d)", sessionID, wrapErr, n)
						continue
					}
					obfsWriteState.follow(payload, dtlsObfsCfg, tp.WrapKey, who)
					payload = plain[:m]
				}
				if atomic.CompareAndSwapUint32(&firstWrapUp, 0, 1) {
					log.Printf("[SESSION #%d] [DEBUG] Successfully decrypted/received the FIRST packet from the TURN relay (%d bytes)", sessionID, len(payload))
				}
				if _, writeErr := pipeA.WriteTo(payload, peer); writeErr != nil {
					return
				}
			}
		}()

		// pipeA → relay (WRAP: add RTP header + encrypt)
		go func() {
			defer relayWg.Done()
			defer sessCancel()
			b := make([]byte, readBufSize)
			for {
				n, _, readErr := pipeA.ReadFrom(b)
				if readErr != nil {
					return
				}
				out := b[:n]
				if useWrap {
					if dtlsObfsCfg != nil && obfsWriteState != nil {
						wrapped, wrapErr := obfsWrapPacket(tp.WrapAEAD, out, dtlsObfsCfg, obfsWriteState)
						if wrapErr != nil {
							log.Printf("[SESSION #%d] OBFS wrap: %v", sessionID, wrapErr)
							return
						}
						out = wrapped
					}
				}
				if atomic.CompareAndSwapUint32(&firstWrapDown, 0, 1) {
					log.Printf("[SESSION #%d] [DEBUG] Successfully encrypted/sent the FIRST packet to the TURN relay (%d bytes)", sessionID, len(out))
				}
				if _, writeErr := relay.WriteTo(out, peer); writeErr != nil {
					return
				}
			}
		}()

		// DTLS with Connection ID support (no SNI)
		cert, err := selfsign.GenerateSelfSigned()
		if err != nil {
			return false, fmt.Errorf("generating the certificate: %w", err)
		}

		// Acquire handshake semaphore
		select {
		case handshakeSem <- struct{}{}:
		case <-sessCtx.Done():
			return false, sessCtx.Err()
		}

		dtlsCfg := &dtls.Config{
			Certificates:          []tls.Certificate{cert},
			InsecureSkipVerify:    true,
			ExtendedMasterSecret:  dtls.RequireExtendedMasterSecret,
			CipherSuites:          []dtls.CipherSuiteID{dtls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
			ConnectionIDGenerator: dtls.OnlySendCIDGenerator(),
			MTU:                   1100,
			// No ServerName (SNI) - less detectable by DPI
		}

		dtlsConn, err := dtls.Client(pipeB, peer, dtlsCfg)
		if err != nil {
			<-handshakeSem
			return false, fmt.Errorf("DTLS client: %w", err)
		}

		hctx, hcancel := context.WithTimeout(sessCtx, 50*time.Second)
		log.Printf("[WORKER #%d] [DTLS] Handshake...", sessionID)
		err = dtlsConn.HandshakeContext(hctx)
		hcancel()
		<-handshakeSem // RELEASE SEMAPHORE IMMEDIATELY AFTER HANDSHAKE

		if err != nil {
			dtlsConn.Close()
			if useWrap {
				errStr := strings.ToLower(err.Error())
				if strings.Contains(errStr, "deadline") || strings.Contains(errStr, "timeout") {
					return false, fmt.Errorf("WRAP_AUTH_TIMEOUT: DTLS timeout, the password/WRAP was not confirmed")
				}
			}
			return false, fmt.Errorf("DTLS handshake: %w", err)
		}
		log.Printf("[WORKER #%d] [DTLS] Connection established ✓", sessionID)
		activeConn = dtlsConn
	}
	defer activeConn.Close()

	// Config request
	if getConfig && configCh != nil && tp.RawMode {
		ip, dnsCSV, mtu, confErr := RequestRawConfig(activeConn, deviceID, password)
		if confErr != nil {
			errStr := confErr.Error()
			if strings.Contains(errStr, "FATAL_AUTH") {
				return false, confErr
			}
			log.Printf("[WORKER #%d] RAW config error: %v", sessionID, confErr)
			// The server saying nothing is how a wrong password arrives: the
			// request is sealed with a key derived from it, so the server
			// cannot read it and has nothing to refuse. Silence is also what
			// an unreachable server sounds like, and this cannot tell them
			// apart, so it reports the silence and the interface says so.
			reportNetifdConfigTimeout()
			// And the session ends rather than carrying on. Without the
			// address there is no device and nothing this worker can do, and
			// it is the only worker asking: staying up meant one lost answer
			// left the tunnel down for the life of the process, with nobody
			// to ask again. Ending it returns the worker to the group's retry.
			return false, fmt.Errorf("no RAW config: %w", confErr)
		} else if ip != "" {
			clearNetifdConfigTimeout()
			conf := fmt.Sprintf("RAWCONF:%s|%s|%d", ip, dnsCSV, mtu)
			select {
			case configCh <- conf:
				configDelivered = true
				log.Printf("[WORKER #%d] RAW config received (ip=%s)", sessionID, ip)
			default:
				configDelivered = true
				log.Printf("[WORKER #%d] The RAW config was already delivered by another worker", sessionID)
			}
		} else {
			// Same again, for the server answering that it has no address for
			// us yet: "retrying later" was not true of anything, because this
			// session went on to carry no config and ask no more.
			log.Printf("[WORKER #%d] The server has not assigned a raw IP yet, asking again", sessionID)
			return false, fmt.Errorf("no RAW config: the server has not assigned an address")
		}
	} else if getConfig && configCh != nil {
		conf, confErr := RequestConfig(activeConn, localPort, deviceID, password)
		if confErr != nil {
			errStr := confErr.Error()
			if strings.Contains(errStr, "FATAL_AUTH") {
				return false, confErr
			}
			log.Printf("[WORKER #%d] Config error: %v", sessionID, confErr)
		} else if conf != "" {
			select {
			case configCh <- conf:
				configDelivered = true
				log.Printf("[WORKER #%d] Config received", sessionID)
			default:
				configDelivered = true
				log.Printf("[WORKER #%d] The config was already delivered by another worker", sessionID)
			}
		} else {
			log.Printf("[WORKER #%d] The server has not issued a WireGuard config yet, retrying later", sessionID)
		}
	} else {
		if authErr := SendAuth(activeConn, deviceID, password); authErr != nil {
			log.Printf("[WORKER #%d] Authorization error: %v", sessionID, authErr)
		}
	}

	log.Printf("[WORKER #%d] [READY] The tunnel is ready ✓", sessionID)
	if getVkAuthMode() == vkAuthModeTeams {
		confirmTeamsStored(getCacheID(creds.CacheStreamID))
	}

	// Register with the dispatcher
	slot := &WorkerSlot{
		ID:     sessionID,
		SendCh: make(chan []byte, workerSendBufFor(sessionSendLimit)),
		PrioCh: make(chan []byte, prioBuf),
	}
	d.Register(slot)
	defer d.Unregister(slot)

	// Proxy activeConn ↔ Dispatcher
	var proxyWg sync.WaitGroup
	proxyWg.Add(3) // +1 for keepalive goroutine

	// Losing the path under a session raises no error, so it has to be noticed
	// actively. See watchSessionPath.
	boundIP := ""
	if a := turnConn.LocalAddr(); a != nil {
		if host, _, err := net.SplitHostPort(a.String()); err == nil {
			boundIP = host
		}
	}
	go watchSessionPath(sessCtx, sessCancel, peer.String(), boundIP, sessionID)

	stopConn := context.AfterFunc(sessCtx, func() {
		_ = activeConn.SetDeadline(time.Now())
	})
	defer stopConn()

	if tp.RawMode {
		// The transport is UDP over TURN, so the server has no way of learning
		// that the connection broke other than a timeout (see handleConnRaw). Say
		// explicitly that the disconnect was deliberate, so the server frees the
		// slot in rawRouter at once instead of waiting for idleness - otherwise
		// "dead" connections from the previous session clutter the round-robin in
		// downlinkLoop when the same device reconnects quickly.
		go func() {
			select {
			case <-ctx.Done():
				_ = activeConn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
				_, _ = activeConn.Write([]byte("DISCONNECT_RAW:" + deviceID))
			case <-sessCtx.Done():
			}
		}()
	}

	// Keepalive: prevents TURN allocation timeout and idle disconnect.
	// The packet is not written straight to activeConn (that would be a second
	// goroutine competing for the conn with the main Writer below) - it goes
	// into slot.PrioCh without blocking, by the same path as small ACK packets,
	// and leaves through the single writer goroutine.
	go func() {
		defer proxyWg.Done()
		t := time.NewTicker(keepaliveInterval)
		defer t.Stop()

		didBytes := make([]byte, 16)
		copy(didBytes, deviceID)

		for {
			select {
			case <-sessCtx.Done():
				return
			case <-t.C:
				size := keepaliveMinSize + rand.Intn(keepaliveSizeRange)
				pkt := getPktBuf(size)
				pkt[0] = keepaliveByte
				copy(pkt[1:17], didBytes)
				for i := 17; i < size; i++ {
					pkt[i] = keepaliveByte
				}
				select {
				case slot.PrioCh <- pkt:
				default:
					putPktBuf(pkt)
				}
			}
		}
	}()

	// Writer: dispatcher → activeConn. PrioCh (small packets/ACKs) is always
	// checked first, ahead of SendCh with ordinary data - otherwise an ACK can
	// sit in the queue behind a large chunk of data.
	go func() {
		defer proxyWg.Done()
		defer sessCancel()
		defer func() {
			for {
				select {
				case p := <-slot.PrioCh:
					putPktBuf(p)
				default:
					goto drainSend
				}
			}
		drainSend:
			for {
				select {
				case p := <-slot.SendCh:
					putPktBuf(p)
				default:
					return
				}
			}
		}()
		for {
			var pkt []byte
			var ok bool
			select {
			case pkt, ok = <-slot.PrioCh:
			default:
				select {
				case <-sessCtx.Done():
					return
				case pkt, ok = <-slot.PrioCh:
				case pkt, ok = <-slot.SendCh:
				}
			}
			if !ok {
				return
			}
			// 3s, not sessionReadTimeout (30 min). The write goes into a
			// UDP socket to the TURN relay rather than reading a long-lived
			// connection; a 30-minute deadline meant a stuck write (a full OS
			// socket buffer, a bad network) would hold the Writer for half an hour
			// while this worker's SendCh/PrioCh queue piles up and/or is dropped
			// by the dispatcher above (see readLoop in dispatcher.go).
			// Paced here because this is the one place every packet leaves
			// by, whichever transport is underneath. The bucket is shared
			// with every other session, so holding this Writer holds the
			// tunnel rather than pushing the next chunk onto a relay that is
			// no freer than this one.
			if sendLimiter != nil {
				if err := sendLimiter.WaitN(sessCtx, len(pkt)); err != nil {
					putPktBuf(pkt)
					return
				}
			}
			_ = activeConn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if atomic.CompareAndSwapUint32(&firstWireWrite, 0, 1) {
				log.Printf("[WORKER #%d] [DEBUG] Sent the FIRST packet into the connection (%d bytes)", sessionID, len(pkt))
			}
			_, writeErr := activeConn.Write(pkt)
			putPktBuf(pkt)
			if writeErr != nil {
				log.Printf("[WORKER #%d] Writer error: %v", sessionID, writeErr)
				if isStaleBindingError(writeErr) {
					stalePathErr.Store(&writeErr)
				}
				return
			}
		}
	}()

	// Reader: activeConn → dispatcher
	go func() {
		defer proxyWg.Done()
		defer sessCancel()
		b := make([]byte, 2000)
		for {
			_ = activeConn.SetReadDeadline(time.Now().Add(sessionReadTimeout))
			n, readErr := activeConn.Read(b)
			if readErr != nil {
				if sessCtx.Err() != nil {
					return
				}
				if ne, ok := readErr.(net.Error); ok && ne.Timeout() {
					continue
				}
				log.Printf("[WORKER #%d] Reader error: %v", sessionID, readErr)
				if isStaleBindingError(readErr) {
					stalePathErr.Store(&readErr)
				}
				return
			}

			// Skip keepalive pong from server
			if n == 1 && b[0] == keepaliveByte {
				continue
			}

			if atomic.CompareAndSwapUint32(&firstWireRead, 0, 1) {
				log.Printf("[WORKER #%d] [DEBUG] Received the FIRST packet from the connection (%d bytes)", sessionID, n)
			}

			pkt := getPktBuf(n)
			copy(pkt, b[:n])
			select {
			case d.ReturnCh <- pkt:
			case <-sessCtx.Done():
				putPktBuf(pkt)
				return
			default:
				// ReturnCh is full - the packet is dropped, but this goroutine
				// does not block. There used to be no default here: if writeLoop
				// could not drain ReturnCh fast enough (say TUN.Write is slow on
				// a particular device), the Reader would wedge on this select
				// and stop reading activeConn.Read() altogether - that is, new
				// packets from the server (including real answers to user
				// traffic) stopped being drained from the OS UDP socket and were
				// lost there, not here. Once the channel filled up it killed all
				// further receive for that worker - the select has to be
				// non-blocking.
				putPktBuf(pkt)
			}
		}
	}()

	proxyWg.Wait()
	sessCancel()
	relayWg.Wait()
	sessionWg.Wait()
	log.Printf("[SESSION #%d] Finished", sessionID)
	// Returning nil here would have the group treat the session as cleanly
	// closed and wait its usual 5-15s. For a dead local address that is the
	// worst move available, so surface the error instead.
	if err := stalePathErr.Load(); err != nil {
		return configDelivered, fmt.Errorf("socket local address is no longer usable: %w", *err)
	}
	if reason := refusal.Load(); reason != nil {
		return configDelivered, fmt.Errorf("the TURN relay refused a refresh (%s), recreating the session", *reason)
	}
	return configDelivered, nil
}

func RunPing(
	ctx context.Context,
	tp *TurnParams,
	peer *net.UDPAddr,
	creds *Credentials,
) (int64, error) {
	startPing := time.Now()

	if len(creds.TurnURLs) == 0 {
		return 0, fmt.Errorf("no TURN URL")
	}
	selectedURL := creds.TurnURLs[0]

	urlhost, urlport, err := net.SplitHostPort(selectedURL)
	if err != nil {
		return 0, err
	}
	if tp.Host != "" {
		urlhost = tp.Host
	}
	if tp.Port != "" {
		urlport = tp.Port
	}
	turnAddr := net.JoinHostPort(urlhost, urlport)

	turnConn, turnConnCloser, err := dialTURNConn(turnAddr, tp.TCPTransport)
	if err != nil {
		return 0, err
	}
	defer turnConnCloser.Close()

	var addrFamily turn.RequestedAddressFamily
	if peer.IP.To4() != nil {
		addrFamily = turn.RequestedAddressFamilyIPv4
	} else {
		addrFamily = turn.RequestedAddressFamilyIPv6
	}

	tc, err := turn.NewClient(&turn.ClientConfig{
		STUNServerAddr:         turnAddr,
		TURNServerAddr:         turnAddr,
		Conn:                   turnConn,
		Net:                    new(stdnet.Net),
		Username:               creds.User,
		Password:               creds.Pass,
		RequestedAddressFamily: addrFamily,
		LoggerFactory:          pionLoggerFactory{},
	})
	if err != nil {
		return 0, err
	}
	defer tc.Close()

	if err = tc.Listen(); err != nil {
		return 0, err
	}

	relay, err := tc.Allocate()
	if err != nil {
		return 0, err
	}
	defer relay.Close()

	pipeA, pipeB := connutil.AsyncPacketPipe()
	defer pipeA.Close()
	defer pipeB.Close()

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	var relayWg sync.WaitGroup
	relayWg.Add(2)

	useWrap := tp.WrapAEAD != nil
	var obfsCfg *ObfsConfig
	var obfsWriteState *ObfsState
	if useWrap {
		obfsCfg = NewObfsConfig(tp.ObfsMode)
		obfsWriteState = NewObfsState()
	}

	// relay → pipeA
	go func() {
		defer relayWg.Done()
		defer sessCancel()
		buf := make([]byte, readBufSize+80)
		plain := make([]byte, readBufSize)
		for {
			n, _, err := relay.ReadFrom(buf)
			if err != nil {
				return
			}
			payload := buf[:n]
			if useWrap {
				if !obfsIsRTPPacket(payload) {
					continue
				}
				m, err := obfsUnwrapPacket(tp.WrapAEAD, payload, plain)
				if err != nil {
					continue
				}
				payload = plain[:m]
			}
			_, _ = pipeA.WriteTo(payload, peer)
		}
	}()

	// pipeA → relay
	go func() {
		defer relayWg.Done()
		defer sessCancel()
		b := make([]byte, readBufSize)
		for {
			n, _, err := pipeA.ReadFrom(b)
			if err != nil {
				return
			}
			out := b[:n]
			if useWrap {
				wrapped, err := obfsWrapPacket(tp.WrapAEAD, out, obfsCfg, obfsWriteState)
				if err != nil {
					return
				}
				out = wrapped
			}
			_, _ = relay.WriteTo(out, peer)
		}
	}()

	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		return 0, err
	}

	dtlsCfg := &dtls.Config{
		Certificates:          []tls.Certificate{cert},
		InsecureSkipVerify:    true,
		ExtendedMasterSecret:  dtls.RequireExtendedMasterSecret,
		CipherSuites:          []dtls.CipherSuiteID{dtls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
		ConnectionIDGenerator: dtls.OnlySendCIDGenerator(),
		MTU:                   1100,
	}

	dtlsConn, err := dtls.Client(pipeB, peer, dtlsCfg)
	if err != nil {
		return 0, err
	}
	defer dtlsConn.Close()

	hctx, hcancel := context.WithTimeout(sessCtx, 15*time.Second)
	defer hcancel()

	err = dtlsConn.HandshakeContext(hctx)
	if err != nil {
		return 0, err
	}

	rtt := time.Since(startPing).Milliseconds()
	// Handshake completes -> we have a successful round trip!
	return rtt, nil
}
