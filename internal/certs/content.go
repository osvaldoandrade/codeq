package certs

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Files are the PEM files of one block of the configuration.
type Files struct {
	// Setting is the key of the block, such as tls.http, or of the one file
	// there is, such as raft.peerHTTPCAFile. The log and the metrics use it.
	Setting string
	// Cert is the certificate, followed by the intermediate ones if there are
	// any, and Key its private key. Both are empty when there is only a CA.
	Cert, Key string
	// CA holds the CAs that the certificate of the other end has to chain to.
	// It is empty when nobody is asked for one.
	CA string
	// Uses are what the certificate has to be good for in the eyes of a peer
	// that trusts CA. A Raft node presents its own to those who connect to it
	// and to those it connects to. Without any the certificate may come from
	// anywhere, a public CA included.
	Uses []x509.ExtKeyUsage
}

// certSetting and caSetting are the keys of the files, which is how the log,
// the metrics and the errors call them.
func (f Files) certSetting() string { return f.Setting + ".certFile" }

func (f Files) caSetting() string {
	if f.Cert == "" {
		return f.Setting
	}
	return f.Setting + ".clientCAFile"
}

// errNoCertificate is what is wrong with a file of CAs that has none.
var errNoCertificate = errors.New("holds no certificate in PEM")

// sums tell one state of the files from another. A file that could not be
// read has the zero sum.
type sums [3][sha256.Size]byte

// content is what the files held when they were read.
type content struct {
	sums sums
	// certificate is nil when there is only a CA.
	certificate *tls.Certificate
	// chain is the certificate with its intermediates, and cas are the CAs.
	chain, cas []*x509.Certificate
	// pool holds cas. It is nil without a CA.
	pool *x509.CertPool
}

// read reads and parses the files. With an error, what it returns has only
// the sums of the files that could be read.
func read(files Files) (*content, error) {
	c := &content{}
	var data [3][]byte
	var errs []error
	for i, file := range [3]struct{ setting, path string }{
		{files.certSetting(), files.Cert},
		{files.Setting + ".keyFile", files.Key},
		{files.caSetting(), files.CA},
	} {
		if file.path == "" {
			continue
		}
		var err error
		if data[i], err = os.ReadFile(filepath.Clean(file.path)); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file.setting, err))
			continue
		}
		c.sums[i] = sha256.Sum256(data[i])
	}
	if len(errs) > 0 {
		return c, errors.Join(errs...)
	}
	return c, errors.Join(c.parseCertificate(files, data[0], data[1]), c.parseCAs(files, data[2]))
}

func (c *content) parseCertificate(files Files, cert, key []byte) error {
	if files.Cert == "" {
		return nil
	}
	certificate, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return fmt.Errorf("%s: %s with the key %s: %w", files.certSetting(), files.Cert, files.Key, err)
	}
	chain, err := x509.ParseCertificates(bytes.Join(certificate.Certificate, nil))
	if err != nil {
		return fmt.Errorf("%s: %s: %w", files.certSetting(), files.Cert, err)
	}
	c.certificate, c.chain = &certificate, chain
	return nil
}

func (c *content) parseCAs(files Files, data []byte) error {
	if files.CA == "" {
		return nil
	}
	c.pool = x509.NewCertPool()
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			continue
		}
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", files.caSetting(), files.CA, err)
		}
		c.cas = append(c.cas, ca)
		c.pool.AddCert(ca)
	}
	if len(c.cas) == 0 {
		return fmt.Errorf("%s: %s: %w", files.caSetting(), files.CA, errNoCertificate)
	}
	return nil
}

// check says why the certificate could not be used at the time at: it is not
// valid then, or a peer that trusts the CA would refuse it.
func (c *content) check(files Files, at time.Time) error {
	if c.certificate == nil {
		return nil
	}
	if err := outOfTime(c.chain[0], at); err != nil {
		return fmt.Errorf("%s: %s: %w", files.certSetting(), files.Cert, err)
	}
	for _, usage := range files.Uses {
		if err := verify(c.chain, c.pool, usage, at); err != nil {
			end := "server"
			if usage == x509.ExtKeyUsageClientAuth {
				end = "client"
			}
			return fmt.Errorf("%s: %s: peers that trust %s would refuse it as the certificate of a %s: %w", files.certSetting(), files.Cert, files.CA, end, err)
		}
	}
	return nil
}

// outOfTime returns an error when the certificate is not valid at the time at.
func outOfTime(certificate *x509.Certificate, at time.Time) error {
	if !at.Before(certificate.NotBefore) && !at.After(certificate.NotAfter) {
		return nil
	}
	return x509.CertificateInvalidError{
		Cert: certificate, Reason: x509.Expired,
		Detail: fmt.Sprintf("valid from %s until %s", certificate.NotBefore.Format(time.RFC3339), certificate.NotAfter.Format(time.RFC3339)),
	}
}

// verify checks that the first certificate of chain leads to one of roots
// and is good for usage at the time at.
func verify(chain []*x509.Certificate, roots *x509.CertPool, usage x509.ExtKeyUsage, at time.Time) error {
	intermediates := x509.NewCertPool()
	for _, certificate := range chain[1:] {
		intermediates.AddCert(certificate)
	}
	_, err := chain[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   at,
		KeyUsages:     []x509.ExtKeyUsage{usage},
	})
	return err
}

// IsExpired reports whether err is about the time only: a certificate that
// is not valid any more, or not yet.
func IsExpired(err error) bool {
	var invalid x509.CertificateInvalidError
	return errors.As(err, &invalid) && invalid.Reason == x509.Expired
}

// Check reads the files and returns what is wrong with them. A certificate
// that is only out of its time (IsExpired) does not keep a server from
// starting.
func Check(files Files) error {
	c, err := read(files)
	if err != nil {
		return err
	}
	return c.checkNow(files, time.Now())
}

// checkNow is check at the time now. When the certificate is out of its time
// it looks for what else is wrong with it, which counts more: a new one from
// the same source would have it too.
func (c *content) checkNow(files Files, now time.Time) error {
	err := c.check(files, now)
	if !IsExpired(err) {
		return err
	}
	if other := c.check(files, c.chain[0].NotAfter); other != nil && !IsExpired(other) {
		return other
	}
	return err
}
