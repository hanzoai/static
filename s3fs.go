package static

import (
	"bufio"
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxObjectSize           = 50 << 20 // 50 MB
	maxZAPFrameSize         = 64 << 20 // 64 MiB
	defaultZAPS3Port        = "18901"
	defaultZAPS3ArchivePort = "18911"
	defaultZAPS3ServerName  = "hanzo-pq-zap.internal"
	zapDialTimeout          = 15 * time.Second
	zapRPCTimeout           = 10 * time.Second

	// ZAP wire framing constants matching zap-proto.io/go and hanzo.ai/s3 (:18901).
	zapHeaderSize        = 16
	zapVersion1   uint16 = 1
	zapVersion2   uint16 = 2
	zapRouterFlag uint16 = 200 << 8

	zapDirRequest  byte = 1
	zapDirResponse byte = 2

	zapRPCStatusOK        uint32 = 200
	zapRPCStatusForbidden uint32 = 403
	zapRPCStatusNotFound  uint32 = 404

	zapS3GetObjectOrdinal uint32 = 1

	zapReqFixedSize  = 28
	zapRespFixedSize = 20

	zapAuthCapSize = 24
	zapGetReqSize  = 72
)

var defaultPQTLSPaths = []string{
	"/certs/hanzo-pq-zap",
	"/etc/hanzo/pq-zap-tls",
	"/etc/hanzo/pq-tls",
}

// ErrPurePQRequired indicates a rejected non-Pure-PQ or HTTP S3 endpoint/cert.
var ErrPurePQRequired = errors.New("static s3: pure-PQ mTLS 1.3 ZAP (:18901) required")

// S3Config holds Pure-PQ ZAP (:18901) S3 backend configuration.
type S3Config struct {
	// IndexFiles tried for a directory request; defaults to index.html/index.htm.
	IndexFiles []string `json:"indexFiles,omitempty"`
	Endpoint   string   `json:"endpoint,omitempty"`  // Pure-PQ ZAP endpoint (e.g. zap://s3.zt:18901)
	Bucket     string   `json:"bucket,omitempty"`    // Bucket name
	Region     string   `json:"region,omitempty"`    // Region (kept for config compatibility)
	AccessKey  string   `json:"accessKey,omitempty"` // Access key ID
	SecretKey  string   `json:"secretKey,omitempty"` // Secret access key
	Prefix     string   `json:"prefix,omitempty"`    // Key prefix
	UseSSL     bool     `json:"useSSL,omitempty"`    // Deprecated: Pure-PQ mTLS 1.3 is always enforced
}

// S3FS implements http.FileSystem backed by Hanzo S3 over Pure-PQ mTLS 1.3 ZAP
// (:18901) with zero HTTP fallback.
type S3FS struct {
	addr    string
	tlsCfg  *tls.Config
	authCap []byte
	bucket  string
	prefix  string
	// index names tried for a DIRECTORY request. S3 has no directories, so the
	// translation has to happen here — see Open.
	index []string

	mu        sync.Mutex
	conn      *tls.Conn
	br        *bufio.Reader
	promiseID atomic.Uint32
}

// NewS3FS creates an http.FileSystem backed exclusively by Hanzo S3 Pure-PQ
// mTLS 1.3 ZAP (:18901). Explicit HTTP/HTTPS/plaintext endpoints fail closed.
func NewS3FS(_ context.Context, cfg S3Config) (*S3FS, error) {
	addr, err := parseS3ZAPEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	tlsCfg, err := loadPurePQTLSConfig(addr)
	if err != nil {
		return nil, err
	}

	index := cfg.IndexFiles
	if len(index) == 0 {
		index = []string{"index.html", "index.htm"}
	}

	return &S3FS{
		addr:    addr,
		tlsCfg:  tlsCfg,
		authCap: encodeZAPAuthCap(cfg.AccessKey, cfg.SecretKey),
		bucket:  cfg.Bucket,
		prefix:  strings.TrimSuffix(cfg.Prefix, "/"),
		index:   index,
	}, nil
}

// parseS3ZAPEndpoint normalizes an S3 endpoint exclusively to Pure-PQ ZAP
// (:18901 / :18911). Canonical zap:// and cutover aliases (zap+pq://,
// zap+purepq://, zap+native+pq://, zap+native://) all dial Pure-PQ mTLS 1.3
// (ML-KEM-1024 + ML-DSA-65) fail-closed. Explicit HTTP/HTTPS and non-Pure-PQ
// schemes are rejected fail-closed, and legacy HTTP ports (:9000, :9005)
// rewrite to :18901.
func parseS3ZAPEndpoint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: empty S3 endpoint", ErrPurePQRequired)
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "http://"),
		strings.HasPrefix(lower, "https://"),
		strings.HasPrefix(lower, "zt+http://"),
		strings.HasPrefix(lower, "zt+https://"),
		strings.HasPrefix(lower, "http+zt://"),
		strings.HasPrefix(lower, "https+zt://"),
		strings.HasPrefix(lower, "zap+tls://"),
		strings.HasPrefix(lower, "zap-http://"),
		strings.HasPrefix(lower, "zap+http://"),
		strings.HasPrefix(lower, "zaphttp://"):
		return "", fmt.Errorf("%w: endpoint %q forbidden; use zap://<host>:18901", ErrPurePQRequired, s)
	case strings.HasPrefix(lower, "zap://"):
		s = strings.TrimRight(s[len("zap://"):], "/")
	case strings.HasPrefix(lower, "zap+purepq://"):
		s = strings.TrimRight(s[len("zap+purepq://"):], "/")
	case strings.HasPrefix(lower, "zap+pq://"):
		s = strings.TrimRight(s[len("zap+pq://"):], "/")
	case strings.HasPrefix(lower, "zap+native+pq://"):
		s = strings.TrimRight(s[len("zap+native+pq://"):], "/")
	case strings.HasPrefix(lower, "zap+native://"):
		s = strings.TrimRight(s[len("zap+native://"):], "/")
	default:
		if strings.Contains(s, "://") {
			return "", fmt.Errorf("%w: endpoint %q forbidden; use zap://<host>:18901", ErrPurePQRequired, s)
		}
		s = strings.TrimRight(s, "/")
	}

	host, port, err := net.SplitHostPort(s)
	if err != nil {
		host, port = s, ""
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("%w: missing host in %q", ErrPurePQRequired, raw)
	}
	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if lowerHost == "s3-http.zt" || lowerHost == "s3-ha.zt" {
		host = "s3.zt"
		lowerHost = "s3.zt"
	}
	defaultPort := defaultZAPS3Port
	if lowerHost == "s3-archive" || strings.HasPrefix(lowerHost, "s3-archive.") {
		defaultPort = defaultZAPS3ArchivePort
	}
	if port == "" || port == "9000" || port == "9005" {
		port = defaultPort
	}
	return net.JoinHostPort(host, port), nil
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func pqBundleExists(dir string) bool {
	if dir == "" {
		return false
	}
	for _, name := range []string{"ca.crt", "tls.crt", "tls.key"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}

func isMLDSACert(cert *x509.Certificate) bool {
	if cert == nil {
		return false
	}
	if cert.SignatureAlgorithm != x509.MLDSA65 && cert.SignatureAlgorithm != x509.MLDSA87 {
		return false
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	return ok && pub != nil
}

func verifyPurePQTLSState(st tls.ConnectionState) error {
	if st.Version != tls.VersionTLS13 {
		return fmt.Errorf("%w: negotiated TLS version 0x%04x, want TLS 1.3", ErrPurePQRequired, st.Version)
	}
	if st.CurveID != tls.MLKEM1024 {
		return fmt.Errorf("%w: negotiated curve %v, want MLKEM1024", ErrPurePQRequired, st.CurveID)
	}
	if st.DidResume || len(st.PeerCertificates) == 0 || len(st.VerifiedChains) == 0 {
		return fmt.Errorf("%w: fresh verified ML-DSA peer certificate required", ErrPurePQRequired)
	}
	for i, c := range st.PeerCertificates {
		if !isMLDSACert(c) {
			return fmt.Errorf("%w: peer cert[%d] uses %v/%v, want ML-DSA", ErrPurePQRequired, i, c.PublicKeyAlgorithm, c.SignatureAlgorithm)
		}
	}
	return nil
}

func loadPurePQTLSConfig(addr string) (*tls.Config, error) {
	certFile := firstNonEmptyEnv("S3_ZAP_TLS_CERT", "INGRESS_ZAP_TLS_CERT", "ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT")
	keyFile := firstNonEmptyEnv("S3_ZAP_TLS_KEY", "INGRESS_ZAP_TLS_KEY", "ZAP_TLS_KEY", "HANZO_ZAP_TLS_KEY")
	caFile := firstNonEmptyEnv("S3_ZAP_TLS_CA", "INGRESS_ZAP_TLS_CA", "ZAP_TLS_CA", "HANZO_ZAP_TLS_CA")
	serverName := firstNonEmptyEnv("S3_ZAP_TLS_SERVER_NAME", "INGRESS_ZAP_TLS_SERVER_NAME", "ZAP_TLS_SERVER_NAME", "HANZO_ZAP_TLS_SERVER_NAME")

	if certFile == "" && keyFile == "" && caFile == "" {
		dir := firstNonEmptyEnv("S3_ZAP_TLS_DIR", "INGRESS_ZAP_TLS_DIR", "ZAP_TLS_DIR", "HANZO_PQ_TLS_DIR", "HA_QUASAR_TLS_DIR")
		if dir == "" {
			for _, d := range defaultPQTLSPaths {
				if pqBundleExists(d) {
					dir = d
					break
				}
			}
		}
		if dir != "" {
			caFile = filepath.Join(dir, "ca.crt")
			certFile = filepath.Join(dir, "tls.crt")
			keyFile = filepath.Join(dir, "tls.key")
		}
	}

	if (certFile == "") != (keyFile == "") {
		return nil, fmt.Errorf("%w: TLS cert and key must both be set", ErrPurePQRequired)
	}

	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		NextProtos:             nil,
		SessionTicketsDisabled: true,
		VerifyConnection:       verifyPurePQTLSState,
	}

	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("%w: read CA %s: %v", ErrPurePQRequired, caFile, err)
		}
		pool := x509.NewCertPool()
		rest := pemBytes
		count := 0
		for len(bytes.TrimSpace(rest)) > 0 {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				return nil, fmt.Errorf("%w: invalid PEM in CA %s", ErrPurePQRequired, caFile)
			}
			if block.Type != "CERTIFICATE" {
				continue
			}
			c, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("%w: parse CA cert[%d]: %v", ErrPurePQRequired, count, err)
			}
			if !isMLDSACert(c) {
				return nil, fmt.Errorf("%w: CA cert[%d] uses %v/%v, want ML-DSA", ErrPurePQRequired, count, c.PublicKeyAlgorithm, c.SignatureAlgorithm)
			}
			pool.AddCert(c)
			count++
		}
		if count == 0 {
			return nil, fmt.Errorf("%w: empty CA bundle %s", ErrPurePQRequired, caFile)
		}
		cfg.RootCAs = pool
	}

	if certFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("%w: load client keypair (%s, %s): %v", ErrPurePQRequired, certFile, keyFile, err)
		}
		if len(pair.Certificate) == 0 {
			return nil, fmt.Errorf("%w: empty client cert chain in %s", ErrPurePQRequired, certFile)
		}
		for i, der := range pair.Certificate {
			c, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, fmt.Errorf("%w: parse client cert[%d]: %v", ErrPurePQRequired, i, err)
			}
			if !isMLDSACert(c) {
				return nil, fmt.Errorf("%w: client cert[%d] uses %v/%v, want ML-DSA", ErrPurePQRequired, i, c.PublicKeyAlgorithm, c.SignatureAlgorithm)
			}
		}
		cfg.Certificates = []tls.Certificate{pair}
	}

	if serverName == "" {
		if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
			if strings.HasSuffix(strings.ToLower(host), ".zt") {
				serverName = defaultZAPS3ServerName
			} else {
				serverName = host
			}
		} else {
			serverName = defaultZAPS3ServerName
		}
	}
	cfg.ServerName = serverName
	return cfg, nil
}

// Open implements http.FileSystem.
//
// A DIRECTORY REQUEST IS TRANSLATED, NOT REFUSED. On a filesystem `Open("/app/")`
// yields a directory and the handler then looks inside it for an index; S3 has no
// directories, so the same intent has to be expressed by asking for the index key
// itself.
func (s *S3FS) Open(name string) (http.File, error) {
	key := strings.TrimPrefix(name, "/")
	if s.prefix != "" {
		key = s.prefix + "/" + key
	}
	if key == "" || strings.HasSuffix(key, "/") {
		for _, idx := range s.index {
			if f, err := s.object(key + idx); err == nil {
				return f, nil
			}
		}
		return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
	}

	if f, err := s.object(key); err == nil {
		return f, nil
	}

	// A BARE DIRECTORY PATH IS STILL A DIRECTORY. `/auth/callback` names the same
	// place as `/auth/callback/`, and every other static host resolves it.
	for _, idx := range s.index {
		if f, err := s.object(key + "/" + idx); err == nil {
			return f, nil
		}
	}
	return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
}

func (s *S3FS) resetConnLocked() {
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
		s.br = nil
	}
}

func (s *S3FS) ensureConnLocked(ctx context.Context) (*tls.Conn, *bufio.Reader, error) {
	if s.conn != nil {
		return s.conn, s.br, nil
	}
	raw, err := (&net.Dialer{Timeout: zapDialTimeout, KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, nil, err
	}
	cfg := s.tlsCfg.Clone()
	cfg.NextProtos = nil
	tc := tls.Client(raw, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, nil, err
	}
	if err := verifyPurePQTLSState(tc.ConnectionState()); err != nil {
		_ = tc.Close()
		return nil, nil, err
	}
	s.conn = tc
	s.br = bufio.NewReaderSize(tc, 64<<10)
	return s.conn, s.br, nil
}

func (s *S3FS) callGetObject(ctx context.Context, key string) ([]byte, int64, time.Time, error) {
	payload := encodeZAPGetObjectReq(s.bucket, key, maxObjectSize)

	s.mu.Lock()
	defer s.mu.Unlock()

	for attempt := range 2 {
		tc, br, err := s.ensureConnLocked(ctx)
		if err != nil {
			return nil, 0, time.Time{}, err
		}
		if dl, ok := ctx.Deadline(); ok {
			_ = tc.SetDeadline(dl)
		}
		pid := s.promiseID.Add(1)
		env := encodeZAPRPCCall(zapS3GetObjectOrdinal, pid, s.authCap, payload)

		var hdr [5]byte
		binary.LittleEndian.PutUint32(hdr[0:4], uint32(1+len(env)))
		hdr[4] = zapDirRequest
		if _, err := tc.Write(hdr[:]); err != nil {
			s.resetConnLocked()
			if attempt == 0 && ctx.Err() == nil {
				continue
			}
			return nil, 0, time.Time{}, err
		}
		if _, err := tc.Write(env); err != nil {
			s.resetConnLocked()
			if attempt == 0 && ctx.Err() == nil {
				continue
			}
			return nil, 0, time.Time{}, err
		}

		status, respBody, err := readZAPRPCResponse(br, pid)
		if err != nil {
			s.resetConnLocked()
			if attempt == 0 && ctx.Err() == nil {
				continue
			}
			return nil, 0, time.Time{}, err
		}
		if status != zapRPCStatusOK {
			msg := strings.TrimSpace(string(respBody))
			switch {
			case status == zapRPCStatusNotFound || strings.HasPrefix(msg, "[S3:NoSuchKey]") || strings.HasPrefix(msg, "[S3:NoSuchBucket]"):
				return nil, 0, time.Time{}, os.ErrNotExist
			case status == zapRPCStatusForbidden || strings.HasPrefix(msg, "[S3:AccessDenied]"):
				return nil, 0, time.Time{}, os.ErrPermission
			default:
				return nil, 0, time.Time{}, fmt.Errorf("s3 zap GetObject status %d: %s", status, msg)
			}
		}
		return decodeZAPGetObjectResp(respBody)
	}
	return nil, 0, time.Time{}, errors.New("s3 zap: connection closed")
}

// object fetches one key over Pure-PQ ZAP (:18901), or reports it absent.
func (s *S3FS) object(key string) (http.File, error) {
	name := "/" + key

	ctx, cancel := context.WithTimeout(context.Background(), zapRPCTimeout)
	defer cancel()

	data, size, mod, err := s.callGetObject(ctx, key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
		}
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	if size > maxObjectSize {
		return nil, &os.PathError{Op: "open", Path: name, Err: fmt.Errorf("object too large: %d bytes", size)}
	}

	return &s3File{
		Reader: bytes.NewReader(data),
		name:   name,
		size:   size,
		mod:    mod,
	}, nil
}

// --- Zero-copy ZAP binary wire helpers (byte-identical to zap-proto.io/go & hanzo.ai/s3) ---

func encodeZAPAuthCap(accessKey, secretKey string) []byte {
	if accessKey == "" && secretKey == "" {
		return nil
	}
	total := zapHeaderSize + zapAuthCapSize + len(accessKey) + len(secretKey)
	buf := make([]byte, total)
	copy(buf[0:4], []byte{'Z', 'A', 'P', 0})
	binary.LittleEndian.PutUint16(buf[4:6], zapVersion1)
	binary.LittleEndian.PutUint32(buf[8:12], zapHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))
	tail := zapHeaderSize + zapAuthCapSize
	if len(accessKey) > 0 {
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+0:], uint32(tail-(zapHeaderSize+0)))
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+4:], uint32(len(accessKey)))
		tail += copy(buf[tail:], accessKey)
	}
	if len(secretKey) > 0 {
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+8:], uint32(tail-(zapHeaderSize+8)))
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+12:], uint32(len(secretKey)))
		copy(buf[tail:], secretKey)
	}
	return buf
}

func encodeZAPGetObjectReq(bucket, key string, maxBytes int64) []byte {
	total := zapHeaderSize + zapGetReqSize + len(bucket) + len(key)
	buf := make([]byte, total)
	copy(buf[0:4], []byte{'Z', 'A', 'P', 0})
	binary.LittleEndian.PutUint16(buf[4:6], zapVersion1)
	binary.LittleEndian.PutUint32(buf[8:12], zapHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))
	tail := zapHeaderSize + zapGetReqSize
	if len(bucket) > 0 {
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+0:], uint32(tail-(zapHeaderSize+0)))
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+4:], uint32(len(bucket)))
		tail += copy(buf[tail:], bucket)
	}
	if len(key) > 0 {
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+8:], uint32(tail-(zapHeaderSize+8)))
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+12:], uint32(len(key)))
		copy(buf[tail:], key)
	}
	if maxBytes > 0 {
		binary.LittleEndian.PutUint64(buf[zapHeaderSize+56:], uint64(maxBytes))
		buf[zapHeaderSize+64] = 1
	}
	return buf
}

func encodeZAPRPCCall(method, promiseID uint32, capBytes, payload []byte) []byte {
	const hdrLen = zapHeaderSize + zapReqFixedSize
	total := hdrLen + len(capBytes) + len(payload)
	buf := make([]byte, total)
	copy(buf[0:4], []byte{'Z', 'A', 'P', 0})
	binary.LittleEndian.PutUint16(buf[4:6], zapVersion2)
	binary.LittleEndian.PutUint16(buf[6:8], zapRouterFlag)
	binary.LittleEndian.PutUint32(buf[8:12], zapHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))

	binary.LittleEndian.PutUint32(buf[zapHeaderSize+0:], method)
	binary.LittleEndian.PutUint32(buf[zapHeaderSize+4:], promiseID)
	pos := hdrLen
	if len(capBytes) > 0 {
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+12:], uint32(pos-(zapHeaderSize+12)))
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+16:], uint32(len(capBytes)))
		pos += copy(buf[pos:], capBytes)
	}
	if len(payload) > 0 {
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+20:], uint32(pos-(zapHeaderSize+20)))
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+24:], uint32(len(payload)))
		copy(buf[pos:], payload)
	}
	return buf
}

func readZAPRPCResponse(br *bufio.Reader, wantPromiseID uint32) (uint32, []byte, error) {
	for {
		var hdr [5]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return 0, nil, err
		}
		n := binary.LittleEndian.Uint32(hdr[0:4])
		if n < 1 || n > maxZAPFrameSize {
			return 0, nil, fmt.Errorf("s3 zap: invalid frame length %d", n)
		}
		body := make([]byte, int(n-1))
		if _, err := io.ReadFull(br, body); err != nil {
			return 0, nil, err
		}
		if hdr[4] != zapDirResponse {
			continue
		}
		if len(body) < zapHeaderSize+zapRespFixedSize || string(body[0:4]) != "ZAP\x00" {
			return 0, nil, errors.New("s3 zap: malformed RPC response")
		}
		rootPos := int(binary.LittleEndian.Uint32(body[8:12]))
		if rootPos < zapHeaderSize || rootPos+zapRespFixedSize > len(body) {
			return 0, nil, errors.New("s3 zap: invalid RPC response root")
		}
		status := binary.LittleEndian.Uint32(body[rootPos+0:])
		pid := binary.LittleEndian.Uint32(body[rootPos+4:])
		if pid != wantPromiseID {
			continue
		}
		respBody, err := zapSliceAt(body, rootPos+12)
		if err != nil {
			return 0, nil, err
		}
		return status, respBody, nil
	}
}

func decodeZAPGetObjectResp(b []byte) ([]byte, int64, time.Time, error) {
	if len(b) < zapHeaderSize+48 || string(b[0:4]) != "ZAP\x00" {
		return nil, 0, time.Time{}, errors.New("s3 zap: malformed GetObjectResponse")
	}
	rootPos := int(binary.LittleEndian.Uint32(b[8:12]))
	if rootPos < zapHeaderSize || rootPos+48 > len(b) {
		return nil, 0, time.Time{}, errors.New("s3 zap: invalid GetObjectResponse root")
	}
	data, err := zapSliceAt(b, rootPos+0)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	size := int64(binary.LittleEndian.Uint64(b[rootPos+32:]))
	sec := int64(binary.LittleEndian.Uint64(b[rootPos+40:]))
	var ns int64
	if rootPos+88 <= len(b) {
		ns = int64(binary.LittleEndian.Uint64(b[rootPos+80:]))
	}
	var mod time.Time
	if ns > 0 {
		mod = time.Unix(0, ns).UTC()
	} else if sec > 0 {
		mod = time.Unix(sec, 0).UTC()
	}
	out := make([]byte, len(data))
	copy(out, data)
	return out, size, mod, nil
}

func zapSliceAt(msg []byte, fieldAbs int) ([]byte, error) {
	if fieldAbs < 0 || fieldAbs+8 > len(msg) {
		return nil, errors.New("s3 zap: pointer out of bounds")
	}
	rel := int(binary.LittleEndian.Uint32(msg[fieldAbs:]))
	ln := int(binary.LittleEndian.Uint32(msg[fieldAbs+4:]))
	if ln == 0 {
		return nil, nil
	}
	start := fieldAbs + rel
	if start < 0 || start+ln > len(msg) || start+ln < start {
		return nil, errors.New("s3 zap: slice out of bounds")
	}
	return msg[start : start+ln], nil
}

type s3File struct {
	*bytes.Reader
	name string
	size int64
	mod  time.Time
}

func (f *s3File) Close() error { return nil }

func (f *s3File) Readdir(int) ([]fs.FileInfo, error) {
	return nil, &os.PathError{Op: "readdir", Path: f.name, Err: os.ErrInvalid}
}

func (f *s3File) Stat() (fs.FileInfo, error) {
	return &s3FileInfo{name: f.name, size: f.size, mod: f.mod}, nil
}

type s3FileInfo struct {
	name string
	size int64
	mod  time.Time
}

func (i *s3FileInfo) Name() string       { return i.name }
func (i *s3FileInfo) Size() int64        { return i.size }
func (i *s3FileInfo) Mode() fs.FileMode  { return 0444 }
func (i *s3FileInfo) ModTime() time.Time { return i.mod }
func (i *s3FileInfo) IsDir() bool        { return false }
func (i *s3FileInfo) Sys() any           { return nil }
