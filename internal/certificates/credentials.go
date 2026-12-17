package certificates

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"

	"google.golang.org/grpc/credentials"

	"github.com/medik8s/self-node-remediation/v5/internal/tlspolicy"
)

const TLSMinVersion = tls.VersionTLS13

func GetServerCredentialsFromCerts(certReader CertStorageReader, policy *tlspolicy.Policy) (credentials.TransportCredentials, error) {

	keyPair, pool, err := prepareCredentials(certReader)
	if err != nil {
		return nil, err
	}

	config := &tls.Config{
		Certificates: []tls.Certificate{*keyPair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   TLSMinVersion,
	}
	if policy != nil {
		policy.Configure(config)
	}
	return credentials.NewTLS(config), nil
}

func PeerClientConfig(certReader CertStorageReader) (*tls.Config, error) {

	keyPair, pool, err := prepareCredentials(certReader)
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		Certificates: []tls.Certificate{*keyPair},
		RootCAs:      pool,
		ServerName:   fixedCertIP.String(),
		MinVersion:   TLSMinVersion,
	}, nil
}

func prepareCredentials(certReader CertStorageReader) (*tls.Certificate, *x509.CertPool, error) {
	caPem, certPem, keyPem, err := certReader.GetCerts()
	if err != nil {
		return nil, nil, err
	}

	keyPair, err := tls.X509KeyPair(certPem.Bytes(), keyPem.Bytes())
	if err != nil {
		return nil, nil, err
	}
	cp := x509.NewCertPool()
	if !cp.AppendCertsFromPEM(caPem.Bytes()) {
		return nil, nil, fmt.Errorf("credentials: failed to append ca cert")
	}
	return &keyPair, cp, nil
}
