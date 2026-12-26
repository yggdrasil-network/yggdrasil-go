package core

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Arceliar/phony"
	"github.com/yggdrasil-network/yggdrasil-go/src/address"
	"golang.org/x/crypto/blake2b"
)

type linkType int

const (
	linkTypePersistent linkType = iota // Statically configured
	linkTypeEphemeral                  // Multicast discovered
	linkTypeIncoming                   // Incoming connection
)

const defaultBackoffLimit = time.Second << 12 // 1h8m16s
const minimumBackoffLimit = time.Second * 5

type links struct {
	phony.Inbox
	core   *Core
	notifs phony.Inbox // Run callbacks outside the links actor.
	tcp    *linkTCP    // TCP interface support
	tls    *linkTLS    // TLS interface support
	unix   *linkUNIX   // UNIX interface support
	socks  *linkSOCKS  // SOCKS interface support
	quic   *linkQUIC   // QUIC interface support
	ws     *linkWS     // WS interface support
	wss    *linkWSS    // WSS interface support
	// _links can only be modified safely from within the links actor
	_links     map[linkInfo]*link
	_listeners map[*Listener]context.CancelFunc
	// _peers can only be modified safely from within the links notifs actor
	_peers   int
	_peersCB func(int)
}

func (l *links) _notifyPeers() {
	if callback := l._peersCB; callback != nil {
		count := l._peers
		l.notifs.Act(nil, func() {
			callback(count)
		})
	}
}

type linkProtocol interface {
	dial(ctx context.Context, url *url.URL, info linkInfo, options linkOptions) (net.Conn, error)
	listen(ctx context.Context, url *url.URL, sintf string) (net.Listener, error)
}

// linkInfo is used as a map key
type linkInfo struct {
	linkType linkType // Persistent, ephemeral or incoming
	uri      string   // Peering URI in complete form
	sintf    string   // Peering source interface (i.e. from InterfacePeers)
}

// link tracks the state of a connection, either persistent or non-persistent
type link struct {
	ctx       context.Context    // Connection context
	cancel    context.CancelFunc // Stop future redial attempts (when peer removed)
	kick      chan struct{}      // Attempt to reconnect now, if backing off
	linkProto string             // Protocol carrier of link, e.g. TCP, AWDL
	// The remaining fields can only be modified safely from within the links actor
	_conn    *linkConn // Connected link, if any, nil if not connected
	_err     error     // Last error on the connection, if any
	_errtime time.Time // Last time an error occurred
}

type linkOptions struct {
	pinnedEd25519Keys map[keyArray]struct{}
	priority          uint8
	tlsSNI            string
	password          []byte
	maxBackoff        time.Duration
}

type Listener struct {
	listener net.Listener
	ctx      context.Context
	Cancel   context.CancelFunc
}

func (l *Listener) Addr() net.Addr {
	return l.listener.Addr()
}

func (l *links) init(c *Core) error {
	l.core = c
	l.tcp = l.newLinkTCP()
	l.tls = l.newLinkTLS(l.tcp)
	l.unix = l.newLinkUNIX()
	l.socks = l.newLinkSOCKS()
	l.quic = l.newLinkQUIC()
	l.ws = l.newLinkWS()
	l.wss = l.newLinkWSS()
	l._links = make(map[linkInfo]*link)
	l._listeners = make(map[*Listener]context.CancelFunc)

	l.Act(nil, l._updateAverages)
	return nil
}

func (l *links) _updateAverages() {
	select {
	case <-l.core.ctx.Done():
		return
	default:
	}

	for _, l := range l._links {
		if l._conn == nil {
			continue
		}
		rx := atomic.LoadUint64(&l._conn.rx)
		tx := atomic.LoadUint64(&l._conn.tx)
		lastrx := atomic.LoadUint64(&l._conn.lastrx)
		lasttx := atomic.LoadUint64(&l._conn.lasttx)
		atomic.StoreUint64(&l._conn.rxrate, rx-lastrx)
		atomic.StoreUint64(&l._conn.txrate, tx-lasttx)
		atomic.StoreUint64(&l._conn.lastrx, rx)
		atomic.StoreUint64(&l._conn.lasttx, tx)
	}

	time.AfterFunc(time.Second, func() {
		l.Act(nil, l._updateAverages)
	})
}

func (l *links) shutdown() {
	phony.Block(l, func() {
		for _, cancel := range l._listeners {
			cancel()
		}
		for _, link := range l._links {
			if link._conn != nil {
				_ = link._conn.Close()
			}
		}
	})
}

type linkError string

func (e linkError) Error() string { return string(e) }

const ErrLinkAlreadyConfigured = linkError("peer is already configured")
const ErrLinkNotConfigured = linkError("peer is not configured")
const ErrLinkPriorityInvalid = linkError("priority value is invalid")
const ErrLinkPinnedKeyInvalid = linkError("pinned public key is invalid")
const ErrLinkPasswordInvalid = linkError("invalid password supplied")
const ErrLinkUnrecognisedSchema = linkError("link schema unknown")
const ErrLinkMaxBackoffInvalid = linkError("max backoff duration invalid")
const ErrLinkSNINotSupported = linkError("SNI not supported on this link type")
const ErrLinkNoSuitableIPs = linkError("peer has no suitable addresses")
const ErrLinkToSelf = linkError("node cannot connect to self")
const ErrLinkResolutionModeInvalid = linkError("invalid domain resolution mode")

func (l *links) add(u *url.URL, sintf string, linkType linkType) error {
	if _, err := l.dialerFor(u); err != nil {
		return err
	}
	var retErr error
	phony.Block(l, func() {
		// Generate the link info and see whether we think we already
		// have an open peering to this peer.
		lu := urlForLinkInfo(*u)
		info := linkInfo{
			linkType: linkType,
			uri:      lu.String(),
			sintf:    sintf,
		}

		// Collect together the link options, these are global options
		// that are not specific to any given protocol.
		options := linkOptions{
			maxBackoff: defaultBackoffLimit,
		}
		for _, pubkey := range u.Query()["key"] {
			sigPub, err := hex.DecodeString(pubkey)
			var sigPubKey keyArray
			if err != nil || len(sigPub) != len(sigPubKey) {
				retErr = ErrLinkPinnedKeyInvalid
				return
			}
			copy(sigPubKey[:], sigPub)
			if options.pinnedEd25519Keys == nil {
				options.pinnedEd25519Keys = map[keyArray]struct{}{}
			}
			options.pinnedEd25519Keys[sigPubKey] = struct{}{}
		}
		if p := u.Query().Get("priority"); p != "" {
			pi, err := strconv.ParseUint(p, 10, 8)
			if err != nil {
				retErr = ErrLinkPriorityInvalid
				return
			}
			options.priority = uint8(pi)
		}
		if p := u.Query().Get("password"); p != "" {
			if len(p) > blake2b.Size {
				retErr = ErrLinkPasswordInvalid
				return
			}
			options.password = []byte(p)
		}
		if p := u.Query().Get("maxbackoff"); p != "" {
			d, err := time.ParseDuration(p)
			if err != nil || d < minimumBackoffLimit {
				retErr = ErrLinkMaxBackoffInvalid
				return
			}
			options.maxBackoff = d
		}

		// SNI headers must contain hostnames and not IP addresses, so we must make sure
		// that we do not populate the SNI with an IP literal. We do this by splitting
		// the host-port combo from the query option and then seeing if it parses to an
		// IP address successfully or not.
		if sni := u.Query().Get("sni"); sni != "" {
			if net.ParseIP(sni) == nil {
				options.tlsSNI = sni
			}
		}
		// If the SNI is not configured still because the above failed then we'll try
		// again but this time we'll use the host part of the peering URI instead.
		if options.tlsSNI == "" {
			if host, _, err := net.SplitHostPort(u.Host); err == nil && net.ParseIP(host) == nil {
				options.tlsSNI = host
			}
		}

		// If we think we're already connected to this peer, load up
		// the existing peer state. Try to kick the peer if possible,
		// which will cause an immediate connection attempt if it is
		// backing off for some reason.
		state := l._links[info]
		if p, ok := l._links[linkInfo{linkTypePersistent, info.uri, info.sintf}]; ok && p != nil {
			// Looks like this peer is already a configured peer, so
			// try to kick it rather than adding it again.
			state = p
		}
		if state != nil {
			select {
			case state.kick <- struct{}{}:
			default:
			}
			retErr = ErrLinkAlreadyConfigured
			return
		}

		// Create the link entry. This will contain the connection
		// in progress (if any), any error details and a context that
		// lets the link be cancelled later.
		state = &link{
			linkProto: strings.ToUpper(u.Scheme),
			kick:      make(chan struct{}),
		}
		state.ctx, state.cancel = context.WithCancel(l.core.ctx)

		// Store the state of the link so that it can be queried later.
		l._links[info] = state

		// Track how many consecutive connection failures we have had,
		// as we will back off exponentially rather than hammering the
		// remote node endlessly.
		var backoff int

		// backoffNow is called when there's a connection error. It
		// will wait for the specified amount of time and then return
		// true, unless the peering context was cancelled (due to a
		// peer removal most likely), in which case it returns false.
		// The caller should check the return value to decide whether
		// or not to give up trying.
		backoffNow := func() bool {
			if backoff >= 0 && backoff < 32 {
				backoff++
			}
			var timeout <-chan time.Time
			if backoff < 0 {
				timeout = make(chan time.Time)
			} else {
				duration := min(time.Second<<backoff, options.maxBackoff)
				timeout = time.After(duration)
			}
			select {
			case <-state.kick:
				if backoff < 0 {
					backoff = 0
				}
				return true
			case <-state.ctx.Done():
				return false
			case <-l.core.ctx.Done():
				return false
			case <-timeout:
				return true
			}
		}

		// resetBackoff is called by the connection handler when the
		// handshake has successfully completed.
		resetBackoff := func() {
			backoff = 0
		}

		// The goroutine is responsible for attempting the connection
		// and then running the handler. If the connection is persistent
		// then the loop will run endlessly, using backoffs as needed.
		// Otherwise the loop will end, cleaning up the link entry.
		go func() {
			defer phony.Block(l, func() {
				if l._links[info] == state {
					delete(l._links, info)
				}
			})
			defer state.cancel()

			// This loop will run each and every time we want to attempt
			// a connection to this peer.
			// TODO get rid of this loop, this is *exactly* what time.AfterFunc is for, we should just send a signal to the links actor to kick off a goroutine as needed
			for {
				select {
				case <-state.ctx.Done():
					// The peering context has been cancelled, so don't try
					// to dial again.
					return
				default:
				}

				conn, err := l.connect(state.ctx, u, info, options)
				if err != nil || conn == nil {
					if err == nil && conn == nil {
						l.core.log.Warnf("Link %q reached inconsistent error state", u.String())
					}
					if linkType == linkTypePersistent {
						// If the link is a persistent configured peering,
						// store information about the connection error so
						// that we can report it through the admin socket.
						phony.Block(l, func() {
							state._conn = nil
							state._err = err
							state._errtime = time.Now()
						})

						// Back off for a bit. If true is returned here, we
						// can continue onto the next loop iteration to try
						// the next connection.
						if backoffNow() {
							continue
						}
						return
					}
					// Ephemeral and incoming connections don't remain
					// after a connection failure, so exit out of the
					// loop and clean up the link entry.
					break
				}

				// The linkConn wrapper allows us to track the number of
				// bytes written to and read from this connection without
				// the help of ironwood.
				lc := &linkConn{
					Conn: conn,
					up:   time.Now(),
				}

				// Update the link state with our newly wrapped connection.
				// Clear the error state.
				var matches bool
				phony.Block(l, func() {
					if l._links[info] != state || state.ctx.Err() != nil {
						return
					}
					state._conn = lc
					state._err = nil
					state._errtime = time.Now()
					matches = true
				})
				if !matches {
					_ = lc.Close()
					return
				}

				// Give the connection to the handler. The handler will block
				// for the lifetime of the connection.
				switch err = l.handler(linkType, options, lc, resetBackoff, false); {
				case errors.Is(err, ErrLinkToSelf):
					// This is a pretty permanent error, don't retry.
					backoff = -1
				case err == nil:
				case errors.Is(err, io.EOF):
				case errors.Is(err, net.ErrClosed):
				default:
					l.core.log.Debugf("Link %s error: %s\n", u.Host, err)
				}

				// The handler has stopped running so the connection is dead,
				// try to close the underlying socket just in case and then
				// update the link state.
				_ = lc.Close()
				phony.Block(l, func() {
					state._conn = nil
					if err == nil {
						err = fmt.Errorf("remote side closed the connection")
					}
					state._err = err
					state._errtime = time.Now()
				})

				// If the link is persistently configured, back off if needed
				// and then try reconnecting. Otherwise, exit out.
				if linkType == linkTypePersistent {
					if backoffNow() {
						continue
					}
				}
				// Ephemeral or incoming connections don't reconnect.
				return
			}
		}()
	})
	return retErr
}

func (l *links) remove(u *url.URL, sintf string, linkType linkType) error {
	var retErr error
	phony.Block(l, func() {
		// Generate the link info and see whether we think we already
		// have an open peering to this peer.
		lu := urlForLinkInfo(*u)
		info := linkInfo{
			linkType: linkType,
			uri:      lu.String(),
			sintf:    sintf,
		}

		// If this peer is already configured then we will close the
		// connection and stop it from retrying.
		state, ok := l._links[info]
		if ok && state != nil {
			state.cancel()
			delete(l._links, info)
			if conn := state._conn; conn != nil {
				retErr = conn.Close()
			}
			return
		}

		retErr = ErrLinkNotConfigured
	})
	return retErr
}

func (l *links) listen(u *url.URL, sintf string, local bool) (*Listener, error) {
	var protocol linkProtocol
	switch strings.ToLower(u.Scheme) {
	case "tcp":
		protocol = l.tcp
	case "tls":
		protocol = l.tls
	case "unix":
		protocol = l.unix
	case "quic":
		protocol = l.quic
	case "ws":
		protocol = l.ws
	case "wss":
		protocol = l.wss
	default:
		return nil, ErrLinkUnrecognisedSchema
	}
	var options linkOptions
	if p := u.Query().Get("priority"); p != "" {
		pi, err := strconv.ParseUint(p, 10, 8)
		if err != nil {
			return nil, ErrLinkPriorityInvalid
		}
		options.priority = uint8(pi)
	}
	if p := u.Query().Get("password"); p != "" {
		if len(p) > blake2b.Size {
			return nil, ErrLinkPasswordInvalid
		}
		options.password = []byte(p)
	}
	ctx, ctxcancel := context.WithCancel(l.core.ctx)
	listener, err := protocol.listen(ctx, u, sintf)
	if err != nil {
		ctxcancel()
		return nil, err
	}
	addr := listener.Addr()
	cancel := func() {
		ctxcancel()
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			l.core.log.Warnf("Error closing %s listener %s: %s", strings.ToUpper(u.Scheme), addr, err)
		}
	}
	li := &Listener{
		listener: listener,
		ctx:      ctx,
		Cancel:   cancel,
	}

	phony.Block(l, func() {
		l._listeners[li] = cancel
	})

	go func() {
		l.core.log.Infof("%s listener started on %s", strings.ToUpper(u.Scheme), addr)
		defer phony.Block(l, func() {
			cancel()
			delete(l._listeners, li)
			l.core.log.Infof("%s listener stopped on %s", strings.ToUpper(u.Scheme), addr)
		})
		for {
			conn, err := li.listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()

				// In order to populate a somewhat sane looking connection
				// URI in the admin socket, we need to replace the host in
				// the listener URL with the remote address.
				pu := *u
				pu.Host = conn.RemoteAddr().String()
				lu := urlForLinkInfo(pu)
				info := linkInfo{
					linkType: linkTypeIncoming,
					uri:      lu.String(),
					sintf:    sintf,
				}

				// Drop duplicate incoming connections to this endpoint.
				var lc *linkConn
				var state *link
				phony.Block(l, func() {
					if l._links[info] != nil {
						return
					}
					state = &link{
						linkProto: strings.ToUpper(u.Scheme),
						kick:      make(chan struct{}),
					}

					// The linkConn wrapper allows us to track the number of
					// bytes written to and read from this connection without
					// the help of ironwood.
					lc = &linkConn{
						Conn: conn,
						up:   time.Now(),
					}

					// Update the link state with our newly wrapped connection.
					// Clear the error state.
					state._conn = lc
					state._err = nil
					state._errtime = time.Time{}

					// Store the state of the link so that it can be queried later.
					l._links[info] = state
				})
				if lc == nil {
					return
				}
				defer phony.Block(l, func() {
					if l._links[info] == state {
						delete(l._links, info)
					}
				})

				// Give the connection to the handler. The handler will block
				// for the lifetime of the connection.
				switch err = l.handler(linkTypeIncoming, options, lc, nil, local); {
				case err == nil:
				case errors.Is(err, io.EOF):
				case errors.Is(err, net.ErrClosed):
				default:
					l.core.log.Debugf("Link %s error: %s\n", u.Host, err)
				}

				// The handler has stopped running so the connection is dead,
				// try to close the underlying socket just in case and then
				// drop the link state.
				_ = lc.Close()
			}(conn)
		}
	}()
	return li, nil
}

func (l *links) connect(ctx context.Context, u *url.URL, info linkInfo, options linkOptions) (net.Conn, error) {
	dialer, err := l.dialerFor(u)
	if err != nil {
		return nil, err
	}
	return dialer.dial(ctx, u, info, options)
}

func (l *links) dialerFor(u *url.URL) (linkProtocol, error) {
	var dialer linkProtocol
	switch strings.ToLower(u.Scheme) {
	case "tcp":
		dialer = l.tcp
	case "tls":
		dialer = l.tls
	case "socks", "sockstls":
		dialer = l.socks
	case "unix":
		dialer = l.unix
	case "quic":
		dialer = l.quic
	case "ws":
		dialer = l.ws
	case "wss":
		dialer = l.wss
	default:
		return nil, ErrLinkUnrecognisedSchema
	}
	return dialer, nil
}

func (l *links) handler(linkType linkType, options linkOptions, conn net.Conn, success func(), local bool) error {
	meta := version_getBaseMetadata()
	meta.publicKey = l.core.public
	meta.priority = options.priority
	metaBytes, err := meta.encode(l.core.secret, options.password)
	if err != nil {
		return fmt.Errorf("failed to generate handshake: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(time.Second * 6)); err != nil {
		return fmt.Errorf("failed to set handshake deadline: %w", err)
	}
	n, err := conn.Write(metaBytes)
	switch {
	case err != nil:
		return fmt.Errorf("write handshake: %w", err)
	case n != len(metaBytes):
		return fmt.Errorf("incomplete handshake send")
	}
	meta = version_metadata{}
	base := version_getBaseMetadata()
	if err := meta.decode(conn, options.password); err != nil {
		_ = conn.Close()
		return err
	}
	if !meta.check() {
		return fmt.Errorf("remote node incompatible version (local %s, remote %s)",
			fmt.Sprintf("%d.%d", base.majorVer, base.minorVer),
			fmt.Sprintf("%d.%d", meta.majorVer, meta.minorVer),
		)
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("failed to clear handshake deadline: %w", err)
	}
	// Check that the node isn't trying to connect to itself.
	if meta.publicKey.Equal(l.core.public) {
		return ErrLinkToSelf
	}
	// Check if the remote side matches the keys we expected. This is a bit of a weak
	// check - in future versions we really should check a signature or something like that.
	if pinned := options.pinnedEd25519Keys; len(pinned) > 0 {
		var key keyArray
		copy(key[:], meta.publicKey)
		if _, allowed := pinned[key]; !allowed {
			return fmt.Errorf("node public key that does not match pinned keys")
		}
	}
	// Check if we're authorized to connect to this key / IP
	if !local {
		var allowed map[[32]byte]struct{}
		phony.Block(l.core, func() {
			allowed = l.core.config._allowedPublicKeys
		})
		isallowed := len(allowed) == 0
		for k := range allowed {
			if bytes.Equal(k[:], meta.publicKey) {
				isallowed = true
				break
			}
		}
		if linkType == linkTypeIncoming && !isallowed {
			return fmt.Errorf("node public key %q is not in AllowedPublicKeys", hex.EncodeToString(meta.publicKey))
		}
	}

	dir := "outbound"
	if linkType == linkTypeIncoming {
		dir = "inbound"
	}
	remoteAddr := net.IP(address.AddrForKey(meta.publicKey)[:]).String()
	remoteStr := fmt.Sprintf("%s@%s", remoteAddr, conn.RemoteAddr())
	localStr := conn.LocalAddr()
	priority := max(meta.priority, options.priority)
	l.core.log.Infof("Connected %s: %s, source %s",
		dir, remoteStr, localStr)
	if success != nil {
		success()
	}

	l.Act(nil, func() {
		l._peers++
		l._notifyPeers()
	})
	defer l.Act(nil, func() {
		l._peers--
		l._notifyPeers()
	})

	err = l.core.HandleConn(meta.publicKey, conn, priority)
	switch err {
	case io.EOF, net.ErrClosed, nil:
		l.core.log.Infof("Disconnected %s: %s, source %s",
			dir, remoteStr, localStr)
	default:
		l.core.log.Infof("Disconnected %s: %s, source %s; error: %s",
			dir, remoteStr, localStr, err)
	}
	return err
}

// Determine (if explicitly requested) what domain record type
// should be preferred when resolving the peer's domain.
func getNetworkForResolver(u *url.URL) (string, error) {
	switch strings.ToLower(u.Query().Get("resolve")) {
	case "":
		return "ip", nil
	case "a":
		return "ip4", nil
	case "aaaa":
		return "ip6", nil
	default:
		return "", ErrLinkResolutionModeInvalid
	}
}

func (l *links) findSuitableIP(ctx context.Context, url *url.URL, fn func(hostname string, ip net.IP, port int) (net.Conn, error)) (net.Conn, error) {
	host, p, err := net.SplitHostPort(url.Host)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(p)
	if err != nil {
		return nil, err
	}
	network, err := getNetworkForResolver(url)
	if err != nil {
		return nil, err
	}

	resp, err := net.DefaultResolver.LookupIP(ctx, network, host)
	if err != nil {
		return nil, err
	}
	var _ips [64]net.IP
	ips := _ips[:0]
	for _, ip := range resp {
		switch {
		case ip.IsUnspecified():
			continue
		case ip.IsMulticast():
			continue
		case ip.IsLinkLocalMulticast():
			continue
		case ip.IsInterfaceLocalMulticast():
			continue
		case l.core.config.peerFilter != nil && !l.core.config.peerFilter(ip):
			continue
		}
		ips = append(ips, ip)
	}
	if len(ips) == 0 {
		return nil, ErrLinkNoSuitableIPs
	}
	for _, ip := range ips {
		var conn net.Conn
		if conn, err = fn(host, ip, port); err != nil {
			url := *url
			url.RawQuery = ""
			l.core.log.Debugln("Dialling", url.Redacted(), "reported error:", err)
			continue
		}
		return conn, nil
	}
	return nil, err
}

func urlForLinkInfo(u url.URL) url.URL {
	u.RawQuery = ""
	return u
}

type linkConn struct {
	// tx and rx are at the beginning of the struct to ensure 64-bit alignment
	// on 32-bit platforms, see https://pkg.go.dev/sync/atomic#pkg-note-BUG
	rx     uint64
	tx     uint64
	rxrate uint64
	txrate uint64
	lastrx uint64
	lasttx uint64
	up     time.Time
	net.Conn
}

func (c *linkConn) Read(p []byte) (n int, err error) {
	n, err = c.Conn.Read(p)
	atomic.AddUint64(&c.rx, uint64(n))
	return
}

func (c *linkConn) Write(p []byte) (n int, err error) {
	n, err = c.Conn.Write(p)
	atomic.AddUint64(&c.tx, uint64(n))
	return
}
