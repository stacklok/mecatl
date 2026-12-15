package contract

import (
	"errors"
	"fmt"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// maxTrustDomainBytes is the SPIFFE-ID trust domain length limit.
const maxTrustDomainBytes = 255

// agentPath is the SPIFFE ID path of agent instances, before
// /<ag_ identifier>.
//
// This is a second copy of the broker's constant of the same name: the broker
// builds the IDs and the contract checks their form, and the contract imports
// no Mecatl package. identitybroker's TestCheckRegistration pins the two to
// the same form.
const agentPath = "/agent"

// ValidateTrustDomain applies the SPIFFE-ID trust domain grammar to td, a
// trust domain name without the spiffe:// scheme: lowercase letters, digits,
// '.', '-' and '_', at most 255 bytes.
func ValidateTrustDomain(td string) error {
	if td == "" {
		return errors.New("trust domain is required")
	}
	if len(td) > maxTrustDomainBytes {
		return fmt.Errorf("trust domain exceeds %d bytes", maxTrustDomainBytes)
	}
	for _, r := range td {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '.' && r != '-' && r != '_' {
			return fmt.Errorf("trust domain %q may contain only lowercase letters, digits, '.', '-' and '_'", td)
		}
	}
	return nil
}

// isAgentID reports whether s has the form of an agent identifier the broker
// issues: ag_ and 26 lowercase base32 characters.
func isAgentID(s string) bool {
	rest, ok := strings.CutPrefix(s, "ag_")
	if !ok || len(rest) != 26 {
		return false
	}
	for _, c := range rest {
		if (c < 'a' || c > 'z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

// CheckRegistration reports whether reg has the form of a registration's
// answer: its agent is an agent instance's SPIFFE ID,
// spiffe://<trust domain>/agent/<ag_ identifier>, and its credential's sub
// names that agent. It reads the credential without verifying it: the broker
// that issued it verifies it on use. A caller that holds an earlier
// registration of the same incarnation also checks that reg names the same
// agent, since the ID carries nothing a caller could predict.
func CheckRegistration(reg Registration) error {
	rest, scheme := strings.CutPrefix(reg.Agent.Subject, "spiffe://")
	trustDomain, agentID, cut := strings.Cut(rest, agentPath+"/")
	if !scheme || !cut || ValidateTrustDomain(trustDomain) != nil || !isAgentID(agentID) {
		return fmt.Errorf("the agent %q is not an agent instance's SPIFFE ID", reg.Agent.Subject)
	}
	var claims jwt.RegisteredClaims
	if _, _, err := jwt.NewParser().ParseUnverified(reg.Credential.Value(), &claims); err != nil {
		return errors.New("the credential is not a JWT")
	}
	if claims.Subject != reg.Agent.Subject {
		return errors.New("the credential names another agent")
	}
	return nil
}
