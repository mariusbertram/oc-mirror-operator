package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync/atomic"

	"github.com/go-logr/logr"
	certutil "k8s.io/client-go/util/cert"
)

// metricsCertificate returns a tls.Config.GetCertificate for the metrics
// server. Each handshake loads the key pair from dir, so a certificate that is
// issued or rotated after startup is served without a rollout.
//
// While the files do not exist (the optional serving-cert Secret is not
// provisioned yet, e.g. on clusters without the OpenShift service CA), a
// self-signed certificate for host is served instead, as controller-runtime
// does when no certificate is configured: the endpoint stays reachable and a
// verifying scraper reports an unknown authority rather than a failed
// handshake. Any other error, such as a key that does not match its
// certificate, fails the handshake.
func metricsCertificate(log logr.Logger, dir, certName, keyName, host string) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), error) {
	certPEM, keyPEM, err := certutil.GenerateSelfSignedCertKey(host, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("generate fallback metrics certificate: %w", err)
	}
	fallback, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load fallback metrics certificate: %w", err)
	}
	certFile, keyFile := filepath.Join(dir, certName), filepath.Join(dir, keyName)
	var usingFallback atomic.Bool
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		switch {
		case err == nil:
			if usingFallback.CompareAndSwap(true, false) {
				log.Info("Serving the provisioned metrics certificate", "cert", certFile)
			}
			return &pair, nil
		case errors.Is(err, fs.ErrNotExist):
			if !usingFallback.Swap(true) {
				log.Info("Metrics certificate not provisioned; serving a self-signed certificate until it is",
					"cert", certFile, "key", keyFile)
			}
			return &fallback, nil
		default:
			return nil, err
		}
	}, nil
}
