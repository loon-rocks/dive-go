package token

import (
	"crypto"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// The scopes dive serve checks on a read token, for [ReadClaims.Scopes].
const (
	// ScopePlansRead lists and describes plans: GET /v1/plans and
	// GET /v1/plans/{plan}.
	ScopePlansRead = "plans:read"
	// ScopeRunsRead reads and follows runs: GET /v1/runs/{run} and its
	// entries.
	ScopeRunsRead = "runs:read"
	// ScopeRunsCancel cancels runs: POST /v1/runs/{run}/cancel.
	ScopeRunsCancel = "runs:cancel"
	// ScopeModelsRead lists the agents a tenant can chat with, as OpenAI
	// models: GET /v1/models.
	ScopeModelsRead = "models:read"
	// ScopeConversationsWrite starts chat conversations:
	// POST /v1/conversations. Each turn in one needs a token from
	// [Signer.Turn].
	ScopeConversationsWrite = "conversations:write"
	// ScopeCatalogRead reads the tenant's catalog: GET /v1/catalog….
	ScopeCatalogRead = "catalog:read"
	// ScopeCatalogWrite changes the tenant's catalog: PUT and
	// DELETE /v1/catalog….
	ScopeCatalogWrite = "catalog:write"
)

// DefaultReadScopes are the scopes of a read token when
// [ReadClaims.Scopes] is empty: every scope a [dive.Client] method other
// than Start and Answer needs.
//
// [dive.Client]: https://pkg.go.dev/github.com/loon-rocks/dive-go#Client
var DefaultReadScopes = []string{ScopePlansRead, ScopeRunsRead, ScopeRunsCancel}

// ChatScopes are the scopes an app's OpenAI client needs besides turn
// tokens: listing the agents as models, starting conversations, and
// reading and cancelling the turns' runs. Pass them as
// [ReadClaims.Scopes].
var ChatScopes = []string{ScopeModelsRead, ScopeConversationsWrite, ScopeRunsRead, ScopeRunsCancel}

// Signer mints run tokens for dive serve with an app's private key.
// dive serve must trust the matching public key and the Signer's issuer.
// Create one with [NewSigner], or [DevSigner] for local development.
//
// A Signer is safe for concurrent use by multiple goroutines.
type Signer struct {
	key    crypto.Signer
	method jwt.SigningMethod
	cfg    config
	now    func() time.Time
}

// StartClaims are the claims of a start token, for [Signer.Start].
type StartClaims struct {
	// Plan is the identifier of the plan the token may start. It is
	// required.
	Plan string

	// Tenant is the tenant the run belongs to. It is required.
	Tenant string

	// User is the user the run acts for, the sub claim. It is required.
	User string

	// TTL is how long the token is valid. Make it longer than the plan
	// takes to run, since the run's tool calls carry the same token. Zero
	// means [DefaultTTL].
	TTL time.Duration

	// Extra adds claims to the token, such as a role that the app's tools
	// check. A name that the token sets itself, such as iss, sub, tenant,
	// plan or jti, is an error.
	Extra map[string]any
}

// ReadClaims are the claims of a read token, for [Signer.Reader].
type ReadClaims struct {
	// Tenant is the tenant whose runs the token can read. It is required.
	Tenant string

	// User is the sub claim. It is required.
	User string

	// Scopes are the scopes the token grants, such as [ScopeRunsRead] or
	// [ChatScopes]. Empty means [DefaultReadScopes].
	Scopes []string

	// TTL is how long the token is valid. Zero means [DefaultTTL].
	TTL time.Duration

	// Extra adds claims to the token. A name that the token sets itself,
	// such as iss, sub, tenant or scope, is an error.
	Extra map[string]any
}

// AnswerClaims are the claims of an answer token, for [Signer.Answer].
type AnswerClaims struct {
	// RunID is the id of the suspended run. The token carries it in its run
	// claim, so the app's tools still see the run's id once the run sends
	// them this token. It is required.
	RunID string

	// Plan is the identifier of the plan the run executes, as
	// [dive.RunView.Plan] reports it. It is required, because the run's
	// tools receive this token in place of the start token.
	//
	// [dive.RunView.Plan]: https://pkg.go.dev/github.com/loon-rocks/dive-go#RunView
	Plan string

	// Tenant is the run's tenant. It is required.
	Tenant string

	// User must be the user who started the run, the sub claim of its start
	// token. It is required.
	User string

	// TTL is how long the token is valid. Make it longer than the rest of
	// the run takes, since the run's tool calls carry this token from the
	// answer on. Zero means [DefaultTTL].
	TTL time.Duration

	// Extra adds claims to the token, as [StartClaims.Extra] does.
	Extra map[string]any
}

// TurnClaims are the claims of a turn token, for [Signer.Turn].
type TurnClaims struct {
	// Session is the id of the conversation the turn runs in, as
	// POST /v1/conversations returned it. It is required.
	Session string

	// Tenant is the conversation's tenant. It is required.
	Tenant string

	// User is the user the turn acts for, the sub claim. It is required.
	User string

	// TTL is how long the token is valid. Make it longer than the turn
	// takes, since the turn's tool calls carry the same token. Zero means
	// [DefaultTTL].
	TTL time.Duration

	// Extra adds claims to the token, as [StartClaims.Extra] does.
	Extra map[string]any
}

// NewSigner returns a Signer that signs with key: an [ed25519.PrivateKey]
// (EdDSA), an [*ecdsa.PrivateKey] on P-256 (ES256) or an
// [*rsa.PrivateKey] (RS256). [ParsePrivateKeyPEM] reads one from a PEM
// file. NewSigner fails when key is nil or of another kind, when the
// [Issuer] option is missing, or when the [Audience] is empty.
func NewSigner(key crypto.Signer, opts ...Option) (*Signer, error) {
	if key == nil {
		return nil, errors.New("token: NewSigner needs a private key")
	}
	method, err := signingMethod(key)
	if err != nil {
		return nil, err
	}
	cfg := newConfig(opts)
	if cfg.issuer == "" {
		return nil, errors.New("token: NewSigner needs an Issuer")
	}
	if cfg.audience == "" {
		return nil, errors.New("token: the Audience can't be empty")
	}
	return &Signer{key: key, method: method, cfg: cfg, now: time.Now}, nil
}

// Start mints a start token for one run of c.Plan and returns it with the
// run's id. The id is a new random UUID, which Start also writes as the
// token's jti, and dive serve uses it as the run's id. Pass the token to
// [dive.Client.Start]. Start fails when c.Plan, c.Tenant or c.User is
// empty or c.Extra names a reserved claim.
//
// [dive.Client.Start]: https://pkg.go.dev/github.com/loon-rocks/dive-go#Client.Start
func (s *Signer) Start(c StartClaims) (Token, string, error) {
	if strings.TrimSpace(c.Plan) == "" {
		return "", "", errors.New("token: a start token needs a Plan")
	}
	runID, err := newUUID()
	if err != nil {
		return "", "", err
	}
	claims, err := s.base(c.Tenant, c.User, c.TTL, c.Extra)
	if err != nil {
		return "", "", err
	}
	claims["plan"] = c.Plan
	claims["jti"] = runID
	tok, err := s.sign(claims)
	if err != nil {
		return "", "", err
	}
	return tok, runID, nil
}

// Answer mints a token that answers the question a suspended run waits
// on, for [dive.Client.Answer]. It carries the same claims as a start
// token, with a new random jti, plus a run claim holding c.RunID. dive
// serve accepts an answer only with a token whose sub is the run's user,
// whose plan claim is the run's plan and whose jti has never started a
// run or brought an earlier answer, so mint a new token for every
// answer. The run then sends this token to its tools in place of the
// start token; a [Verifier] reports the run claim as [Claims.RunID]. Answer
// fails when c.RunID, c.Plan, c.Tenant or c.User is empty or c.Extra
// names a reserved claim.
//
// [dive.Client.Answer]: https://pkg.go.dev/github.com/loon-rocks/dive-go#Client.Answer
func (s *Signer) Answer(c AnswerClaims) (Token, error) {
	if strings.TrimSpace(c.RunID) == "" {
		return "", errors.New("token: an answer token needs a RunID")
	}
	if strings.TrimSpace(c.Plan) == "" {
		return "", errors.New("token: an answer token needs a Plan")
	}
	claims, err := s.base(c.Tenant, c.User, c.TTL, c.Extra)
	if err != nil {
		return "", err
	}
	jti, err := newUUID()
	if err != nil {
		return "", err
	}
	claims["plan"] = c.Plan
	claims["run"] = c.RunID
	claims["jti"] = jti
	return s.sign(claims)
}

// Turn mints a turn token for one chat turn in the conversation
// c.Session, and returns it with the turn's id. The id is a new random
// UUID, which Turn also writes as the token's jti; dive serve uses it as
// the id of the turn's run and of the OpenAI Response that
// POST /v1/responses returns, so [dive.Client.Wait] and
// [dive.Client.Entries] follow the turn by it. Send the token as the API
// key of that one request, and mint a new one for every turn: a jti that
// already started a run gets 409 idempotency_violation naming that run.
// Turn fails when c.Session, c.Tenant or c.User is empty or c.Extra names
// a reserved claim.
//
// [dive.Client.Wait]: https://pkg.go.dev/github.com/loon-rocks/dive-go#Client.Wait
// [dive.Client.Entries]: https://pkg.go.dev/github.com/loon-rocks/dive-go#Client.Entries
func (s *Signer) Turn(c TurnClaims) (Token, string, error) {
	if strings.TrimSpace(c.Session) == "" {
		return "", "", errors.New("token: a turn token needs a Session")
	}
	claims, err := s.base(c.Tenant, c.User, c.TTL, c.Extra)
	if err != nil {
		return "", "", err
	}
	runID, err := newUUID()
	if err != nil {
		return "", "", err
	}
	claims["session"] = c.Session
	claims["jti"] = runID
	tok, err := s.sign(claims)
	if err != nil {
		return "", "", err
	}
	return tok, runID, nil
}

// Reader mints a read token, which lists plans and reads, follows and
// cancels the runs of c.Tenant as its scopes allow. Reader fails when
// c.Tenant or c.User is empty or c.Extra names a reserved claim.
func (s *Signer) Reader(c ReadClaims) (Token, error) {
	scopes := c.Scopes
	if len(scopes) == 0 {
		scopes = DefaultReadScopes
	}
	claims, err := s.base(c.Tenant, c.User, c.TTL, c.Extra)
	if err != nil {
		return "", err
	}
	claims["scope"] = strings.Join(scopes, " ")
	return s.sign(claims)
}

func (s *Signer) base(tenant, user string, ttl time.Duration, extra map[string]any) (jwt.MapClaims, error) {
	if strings.TrimSpace(tenant) == "" {
		return nil, errors.New("token: a token needs a Tenant")
	}
	if strings.TrimSpace(user) == "" {
		return nil, errors.New("token: a token needs a User")
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	now := s.now()
	claims := jwt.MapClaims{}
	for name, value := range extra {
		if reserved[name] {
			return nil, fmt.Errorf("token: %q is a reserved claim", name)
		}
		claims[name] = value
	}
	claims["iss"] = s.cfg.issuer
	claims["aud"] = s.cfg.audience
	claims["sub"] = user
	claims["tenant"] = tenant
	claims["iat"] = now.Unix()
	claims["exp"] = now.Add(ttl).Unix()
	return claims, nil
}

func (s *Signer) sign(claims jwt.MapClaims) (Token, error) {
	signed, err := jwt.NewWithClaims(s.method, claims).SignedString(s.key)
	if err != nil {
		return "", fmt.Errorf("token: couldn't sign: %w", err)
	}
	return Token(signed), nil
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("token: couldn't make a run id: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
