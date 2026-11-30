// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"crypto/x509"
	"encoding/asn1"
	"net"
)

// AuthMechanism identifies the authentication mechanism used during
// association establishment.
//
// The zero value is [AuthMechanismUnknown]. It indicates that an
// authentication mechanism was presented but could not be classified.
// Absence of authentication is represented by [AuthMechanismNone].
type AuthMechanism int

const (
	// AuthMechanismUnknown indicates the peer presented an ACSE
	// authentication mechanism that this library does not recognize.
	// The raw OID is available in [AuthContext].MechanismOID.
	AuthMechanismUnknown AuthMechanism = iota

	// AuthMechanismNone indicates no authentication was provided —
	// no ACSE auth fields and no TLS peer certificate.
	AuthMechanismNone

	// AuthMechanismACSEPassword indicates ACSE password authentication
	// (mechanism OID 2.2.3.1). The password is available in
	// [AuthContext].Password.
	//
	// SECURITY: ACSE password auth transmits credentials inside the
	// AARQ. Without TLS, the password travels in the clear. Password
	// auth should normally be combined with TLS transport security.
	AuthMechanismACSEPassword

	// AuthMechanismTLSCertificate indicates TLS-level peer certificate
	// authentication. This mechanism is inferred when no ACSE
	// authentication is present but the TLS transport provides peer
	// certificates. The leaf certificate is available in
	// [AuthContext].PeerCertificate.
	//
	// The mechanism says only that a certificate was presented. The
	// certificate is verified against the listener's ClientCAs only when
	// its tls.Config sets ClientAuth to tls.VerifyClientCertIfGiven or
	// tls.RequireAndVerifyClientCert; with tls.RequestClientCert or
	// tls.RequireAnyClientCert any certificate, also a self-signed one
	// with any subject, is accepted. [AuthContext].PeerCertificateVerified
	// reports which case applies.
	AuthMechanismTLSCertificate
)

func (m AuthMechanism) String() string {
	switch m {
	case AuthMechanismUnknown:
		return "Unknown"
	case AuthMechanismNone:
		return "None"
	case AuthMechanismACSEPassword:
		return "ACSEPassword"
	case AuthMechanismTLSCertificate:
		return "TLSCertificate"
	default:
		return "AuthMechanism(?)"
	}
}

// ApplicationReference identifies a calling or called application by
// its AP-title (Application Process title) and optional AE-qualifier
// (Application Entity qualifier).
//
// In MMS/IEC 61850, these are carried in the ACSE AARQ and are the
// primary identity for association-level access control decisions.
type ApplicationReference struct {
	// APTitle is the application process title as an OID.
	APTitle asn1.ObjectIdentifier

	// AEQualifier is the application entity qualifier. Nil when absent.
	AEQualifier *int
}

// AuthContext holds all authentication-relevant information for an
// incoming association. It is passed to the [Authenticator] callback
// during association establishment.
//
// Fields are populated from the ACSE AARQ and, where available, from
// TLS transport state. Absent optional fields are nil/zero.
type AuthContext struct {
	// Mechanism is the normalized authentication mechanism.
	//
	// [AuthMechanismTLSCertificate] is transport-derived: the server
	// infers it when no ACSE mechanism is present but the TLS transport
	// provides a peer certificate. It does not correspond to an ACSE
	// mechanism-name OID; [MechanismOID] will be nil in that case.
	Mechanism AuthMechanism

	// MechanismOID is the ACSE mechanism OID from the AARQ, decoded
	// from BER into a structured OID. Nil when no mechanism was
	// presented. For password auth this is {2, 2, 3, 1}.
	MechanismOID asn1.ObjectIdentifier

	// Password is the ACSE password bytes, populated when Mechanism
	// is [AuthMechanismACSEPassword]. This is a defensive copy; the
	// caller's original slice is not shared.
	Password []byte

	// CallingApplication is the calling AP-title and AE-qualifier
	// from the AARQ. Nil when not present. It is claimed by the peer:
	// any peer can send any AP-title, so it identifies an authenticated
	// peer only together with a password or a verified certificate.
	CallingApplication *ApplicationReference

	// CalledApplication is the called AP-title and AE-qualifier from the
	// AARQ: the application the peer asks for. Nil when the AARQ carries
	// no called AP-title. Like CallingApplication it is claimed by the
	// peer, not authenticated. Since v1.13.0.
	CalledApplication *ApplicationReference

	// PeerCertificate is the leaf TLS peer certificate, populated when
	// the transport is TLS-secured and the peer presented a certificate.
	// Nil when TLS is not active or no peer certificate was provided.
	//
	// It is verified only when PeerCertificateVerified is true. With
	// tls.Config.ClientAuth set to tls.RequestClientCert or
	// tls.RequireAnyClientCert, crypto/tls does not verify it: an
	// application that pins such certificates itself must compare the
	// whole certificate (for example its raw bytes or public key), not
	// the subject.
	PeerCertificate *x509.Certificate

	// PeerCertificateVerified reports whether crypto/tls verified
	// PeerCertificate against the listener's ClientCAs (the connection
	// state has at least one verified chain). It is true only when the
	// listener's tls.Config sets ClientAuth to tls.VerifyClientCertIfGiven
	// or tls.RequireAndVerifyClientCert and the peer presented a
	// certificate that chains to a trusted CA. False when no certificate
	// was presented.
	PeerCertificateVerified bool

	// RemoteAddr is the network address of the remote peer. Nil when
	// the transport does not expose address information.
	RemoteAddr net.Addr
}

// HasTLSCertificate reports whether a TLS peer certificate is available.
func (a *AuthContext) HasTLSCertificate() bool {
	return a.PeerCertificate != nil
}

// HasCallingApplication reports whether the AARQ contained a calling
// AP-title / AE-qualifier.
func (a *AuthContext) HasCallingApplication() bool {
	return a.CallingApplication != nil
}

// AuthResult is the outcome of an [Authenticator] callback.
type AuthResult struct {
	// Accept indicates whether the association should be accepted.
	Accept bool

	// Token is an opaque application security token or principal that
	// the authenticator attaches to the association. It is stored on
	// the [ServerConn] and can be retrieved by upper layers (e.g.
	// go-iec61850) via [ServerConn.AuthToken].
	Token any
}

// Authenticator is a server callback invoked during association
// establishment to decide whether to accept or reject the peer.
//
// It receives a [context.Context] (with the Serve deadline if any) and
// the [AuthContext] describing the association's authentication material.
//
// Return an [AuthResult] with Accept=true to accept, or Accept=false to
// reject. The error return is reserved for internal failures (e.g.
// backend lookup errors); returning a non-nil error also rejects the
// association.
//
// If not set on [ServerOptions], all associations are accepted with a
// nil token.
//
// An Authenticator that does not return normally is logged with its stack
// and the association is refused as for an error; the error [Server.Serve]
// returns matches [ErrAuthenticationFailed] and [ErrCallbackFailed]. One
// that calls runtime.Goexit refuses too: the transport is closed without
// an AARE and Serve's goroutine ends ([ErrCallbackExited]).
//
// It is a delegated decision point: the server hands it the decision ISO
// 8650-1 leaves to the implementation, whether the authentication value
// belongs to a peer allowed to associate. An implementation compares a
// password in constant time (crypto/subtle), accepts a certificate only
// when [AuthContext.PeerCertificateVerified] or by pinning its exact
// bytes, and treats the AP-titles as claimed. It runs on the goroutine of
// [Server.Serve] after the AARQ and its Initiate-Request were decoded and
// the association took one of the MaxAssociations slots, which it holds
// while the Authenticator runs. ctx carries the AssociationTimeout
// deadline and ends when Serve's context ends. An accept returned after
// that deadline, after ctx ended or after [Server.Shutdown] started
// refuses ([ErrDecisionEnded]). A refusal is an AARE with result
// rejected-permanent and an authentication diagnostic of ISO 8650-1
// (authentication-required without a mechanism, mechanism-name not
// recognized, authentication-failure otherwise). An accept grants the
// association for its life; [ServerConn.Abort] ends it, and the
// [Authorizer] decides each request on it.
//
// Example authenticator for ACSE password policy:
//
//	func myAuth(_ context.Context, auth *mms.AuthContext) (mms.AuthResult, error) {
//	    if auth.Mechanism != mms.AuthMechanismACSEPassword {
//	        return mms.AuthResult{}, nil // reject: wrong mechanism
//	    }
//	    if subtle.ConstantTimeCompare(auth.Password, []byte("secret")) != 1 {
//	        return mms.AuthResult{}, nil // reject: wrong password
//	    }
//	    return mms.AuthResult{Accept: true, Token: "operator"}, nil
//	}
//
// Example authenticator for TLS client certificate policy:
//
//	func tlsAuth(_ context.Context, auth *mms.AuthContext) (mms.AuthResult, error) {
//	    // The listener's tls.Config sets ClientAuth to
//	    // tls.RequireAndVerifyClientCert and ClientCAs to the trusted CAs.
//	    if auth.PeerCertificate == nil || !auth.PeerCertificateVerified {
//	        return mms.AuthResult{}, nil // reject: no verified peer cert
//	    }
//	    cn := auth.PeerCertificate.Subject.CommonName
//	    if !isAllowedOperator(cn) {
//	        return mms.AuthResult{}, nil
//	    }
//	    return mms.AuthResult{Accept: true, Token: cn}, nil
//	}
//
// Example authenticator for AP-title policy:
//
//	func apTitleAuth(_ context.Context, auth *mms.AuthContext) (mms.AuthResult, error) {
//	    if auth.CallingApplication == nil {
//	        return mms.AuthResult{}, nil
//	    }
//	    if !auth.CallingApplication.APTitle.Equal(allowedTitle) {
//	        return mms.AuthResult{}, nil
//	    }
//	    return mms.AuthResult{Accept: true}, nil
//	}
type Authenticator func(ctx context.Context, auth *AuthContext) (AuthResult, error)
