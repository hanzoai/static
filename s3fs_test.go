package static

import (
	"bufio"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func genTestMLDSA65PKI(t *testing.T, dir string) (caFile, cliCert, cliKey string, caPool *x509.CertPool, srvPair tls.Certificate) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(ca): %v", err)
	}
	caTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-static-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	caFile = filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	caPool = x509.NewCertPool()
	caPool.AddCert(caCert)

	makeLeaf := func(name string) (string, string, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", name, err)
		}
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			DNSNames:     []string{"hanzo-pq-zap.internal", "localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		kb, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		cf := filepath.Join(dir, name+".crt")
		kf := filepath.Join(dir, name+".key")
		if err := os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			t.Fatal(err)
		}
		pair, err := tls.LoadX509KeyPair(cf, kf)
		if err != nil {
			t.Fatal(err)
		}
		return cf, kf, pair
	}

	_, _, srvPair = makeLeaf("server")
	cliCert, cliKey, _ = makeLeaf("tls")
	return
}

func startFakeZAPS3(t *testing.T, objs map[string][]byte) (addr, caFile, cliCert, cliKey string) {
	t.Helper()
	dir := t.TempDir()
	caFile, cliCert, cliKey, caPool, srvPair := genTestMLDSA65PKI(t, dir)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		NextProtos:             nil,
		SessionTicketsDisabled: true,
		Certificates:           []tls.Certificate{srvPair},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
	})
	t.Cleanup(func() { _ = tlsLn.Close() })

	go func() {
		for {
			c, err := tlsLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					var hdr [5]byte
					if _, err := io.ReadFull(br, hdr[:]); err != nil {
						return
					}
					n := binary.LittleEndian.Uint32(hdr[0:4])
					if n < 1 || n > maxZAPFrameSize {
						return
					}
					env := make([]byte, int(n-1))
					if _, err := io.ReadFull(br, env); err != nil {
						return
					}
					rootPos := int(binary.LittleEndian.Uint32(env[8:12]))
					pid := binary.LittleEndian.Uint32(env[rootPos+4:])
					payload, err := zapSliceAt(env, rootPos+20)
					if err != nil {
						return
					}
					pRoot := int(binary.LittleEndian.Uint32(payload[8:12]))
					bucketBytes, _ := zapSliceAt(payload, pRoot+0)
					keyBytes, _ := zapSliceAt(payload, pRoot+8)
					full := string(bucketBytes) + "/" + string(keyBytes)

					var status uint32
					var respBody []byte
					if data, ok := objs[full]; ok {
						status = zapRPCStatusOK
						const respFixed = 88
						total := zapHeaderSize + respFixed + len(data)
						respBody = make([]byte, total)
						copy(respBody[0:4], []byte{'Z', 'A', 'P', 0})
						binary.LittleEndian.PutUint16(respBody[4:6], zapVersion1)
						binary.LittleEndian.PutUint32(respBody[8:12], zapHeaderSize)
						binary.LittleEndian.PutUint32(respBody[12:16], uint32(total))
						if len(data) > 0 {
							pos := zapHeaderSize + respFixed
							binary.LittleEndian.PutUint32(respBody[zapHeaderSize+0:], uint32(pos-(zapHeaderSize+0)))
							binary.LittleEndian.PutUint32(respBody[zapHeaderSize+4:], uint32(len(data)))
							copy(respBody[pos:], data)
						}
						binary.LittleEndian.PutUint64(respBody[zapHeaderSize+32:], uint64(len(data)))
						binary.LittleEndian.PutUint64(respBody[zapHeaderSize+40:], uint64(time.Date(2026, 12, 31, 4, 0, 0, 0, time.UTC).Unix()))
					} else {
						status = zapRPCStatusNotFound
						respBody = []byte("[S3:NoSuchKey] not found")
					}

					const rHdr = zapHeaderSize + zapRespFixedSize
					rEnv := make([]byte, rHdr+len(respBody))
					copy(rEnv[0:4], []byte{'Z', 'A', 'P', 0})
					binary.LittleEndian.PutUint16(rEnv[4:6], zapVersion2)
					binary.LittleEndian.PutUint16(rEnv[6:8], zapRouterFlag)
					binary.LittleEndian.PutUint32(rEnv[8:12], zapHeaderSize)
					binary.LittleEndian.PutUint32(rEnv[12:16], uint32(len(rEnv)))
					binary.LittleEndian.PutUint32(rEnv[zapHeaderSize+0:], status)
					binary.LittleEndian.PutUint32(rEnv[zapHeaderSize+4:], pid)
					if len(respBody) > 0 {
						binary.LittleEndian.PutUint32(rEnv[zapHeaderSize+12:], uint32(rHdr-(zapHeaderSize+12)))
						binary.LittleEndian.PutUint32(rEnv[zapHeaderSize+16:], uint32(len(respBody)))
						copy(rEnv[rHdr:], respBody)
					}
					var outHdr [5]byte
					binary.LittleEndian.PutUint32(outHdr[0:4], uint32(1+len(rEnv)))
					outHdr[4] = zapDirResponse
					_, _ = conn.Write(outHdr[:])
					_, _ = conn.Write(rEnv)
				}
			}(c)
		}
	}()

	return rawLn.Addr().String(), caFile, cliCert, cliKey
}

func TestParseS3ZAPEndpoint_PurePQOnly(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{"zap://s3.zt", "s3.zt:9999"},
		{"zap://s3.zt:18901", "s3.zt:18901"},
		{"zap://s3-ha.hanzo.svc:18901", "s3-ha.hanzo.svc:18901"},
		{"zap://s3-archive.zt", "s3-archive.zt:9999"},
		{"zap://s3-archive.zt:18911", "s3-archive.zt:18911"},
		{"s3-http.zt:9005", "s3.zt:9999"},
		{"s3-ha.hanzo.svc:9005", "s3-ha.hanzo.svc:9999"},
		{"s3.hanzo.svc:9000", "s3.hanzo.svc:9999"},
		{"s3.hanzo.svc", "s3.hanzo.svc:9999"},
		{"zap+pq://s3-ha.hanzo.svc:18901", "s3-ha.hanzo.svc:18901"},
		{"zap+purepq://127.0.0.1:45678", "127.0.0.1:45678"},
		{"zap+native+pq://s3.zt:18901", "s3.zt:18901"},
		{"zap+native://s3.zt:18901", "s3.zt:18901"},
	}
	for _, tc := range valid {
		got, err := parseS3ZAPEndpoint(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("parseS3ZAPEndpoint(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}

	for _, bad := range []string{
		"http://s3-ha:9005",
		"https://s3-ha:9005",
		"zt+http://s3.zt",
		"zt+https://s3.zt",
		"http+zt://s3.zt",
		"https+zt://s3.zt",
		"zap+tls://s3-ha:18901",
		"zap-http://s3-ha:18901",
	} {
		if _, err := parseS3ZAPEndpoint(bad); !errors.Is(err, ErrPurePQRequired) {
			t.Errorf("parseS3ZAPEndpoint(%q) err = %v, want ErrPurePQRequired", bad, err)
		}
	}
}

func TestS3FSOverPurePQZAP(t *testing.T) {
	addr, caFile, cliCert, cliKey := startFakeZAPS3(t, map[string][]byte{
		"hanzo-sites/docs/index.html":               []byte("<h1>docs</h1>"),
		"hanzo-sites/docs/auth/callback/index.html": []byte("<h1>cb</h1>"),
		"hanzo-sites/docs/app.js":                   []byte("console.log(1)"),
	})

	t.Setenv("S3_ZAP_TLS_CA", caFile)
	t.Setenv("S3_ZAP_TLS_CERT", cliCert)
	t.Setenv("S3_ZAP_TLS_KEY", cliKey)
	t.Setenv("S3_ZAP_TLS_SERVER_NAME", "hanzo-pq-zap.internal")

	for _, scheme := range []string{"zap://", "zap+pq://", "zap+native+pq://"} {
		fsys, err := NewS3FS(context.Background(), S3Config{
			Endpoint:  scheme + addr,
			Bucket:    "hanzo-sites",
			Prefix:    "docs",
			AccessKey: "ak",
			SecretKey: "sk",
		})
		if err != nil {
			t.Fatalf("NewS3FS(%s): %v", scheme, err)
		}

		for path, want := range map[string]string{
			"/":              "<h1>docs</h1>",
			"/auth/callback": "<h1>cb</h1>",
			"/app.js":        "console.log(1)",
		} {
			f, err := fsys.Open(path)
			if err != nil {
				t.Fatalf("Open(%s, %q): %v", scheme, path, err)
			}
			got, err := io.ReadAll(f)
			_ = f.Close()
			if err != nil || string(got) != want {
				t.Fatalf("Open(%s, %q) = (%q, %v), want %q", scheme, path, got, err, want)
			}
		}

		if _, err := fsys.Open("/does-not-exist"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Open(%s, /does-not-exist) err = %v, want os.ErrNotExist", scheme, err)
		}
	}
}
