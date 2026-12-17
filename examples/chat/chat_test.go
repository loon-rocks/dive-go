package chat_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	dive "github.com/loon-rocks/dive-go"
	"github.com/loon-rocks/dive-go/examples/chat"
	"github.com/loon-rocks/dive-go/token"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
)

type fakeDive struct {
	mu       sync.Mutex
	keys     map[string][]string
	bodies   []map[string]any
	verifier *token.Verifier
}

func (f *fakeDive) key(r *http.Request) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.keys[r.URL.Path] = append(f.keys[r.URL.Path], key)
	return key
}

func newFakeDive(t *testing.T) (*fakeDive, *token.Signer, string) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := token.NewSigner(priv, token.Issuer("https://app.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeDive{keys: map[string][]string{}, verifier: token.NewVerifier(pub, token.Issuer("https://app.example.com"))}
	mux := http.NewServeMux()
	jsonType := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			h(w, r)
		}
	}
	mux.HandleFunc("GET /v1/models", jsonType(func(w http.ResponseWriter, r *http.Request) {
		f.key(r)
		io.WriteString(w, `{"object":"list","data":[{"id":"support","object":"model","created":0,"owned_by":"app","description":"Answers questions about orders."}]}`)
	}))
	mux.HandleFunc("POST /v1/conversations", jsonType(func(w http.ResponseWriter, r *http.Request) {
		f.key(r)
		io.WriteString(w, `{"id":"a91e04c2b7d1","object":"conversation","created_at":1762880531,"metadata":{}}`)
	}))
	mux.HandleFunc("POST /v1/responses", jsonType(func(w http.ResponseWriter, r *http.Request) {
		claims, err := f.verifier.Verify(f.key(r))
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"code":"invalid_token","message":"bad token"}}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		if body["conversation"] != claims.Session {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"code":"forbidden","message":"the token is for another conversation"}}`)
			return
		}
		response := fmt.Sprintf(`{"id":%q,"object":"response","created_at":1762880533,"status":"completed","model":%q,"output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Order 7 shipped.","annotations":[]}]}],"error":null,"usage":null,"conversation":{"id":%q}}`, claims.ID, body["model"], claims.Session)
		if body["stream"] != true {
			io.WriteString(w, response)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Order 7 \",\"sequence_number\":0}\n\n")
		fmt.Fprintf(w, "event: dive.handoff\ndata: {\"type\":\"dive.handoff\",\"from\":\"support\",\"to\":\"billing\",\"sequence_number\":1}\n\n")
		fmt.Fprintf(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"shipped.\",\"sequence_number\":2}\n\n")
		fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":3,\"response\":%s}\n\n", response)
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, signer, srv.URL
}

func TestEveryTurnHasItsOwnKey(t *testing.T) {
	f, signer, url := newFakeDive(t)
	ctx := context.Background()
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com", Scopes: token.ChatScopes})
	if err != nil {
		t.Fatal(err)
	}
	client := chat.NewOpenAI(url, read)
	models, err := client.Models.List(ctx)
	if err != nil || len(models.Data) != 1 || models.Data[0].ID != "support" {
		t.Fatalf("models %+v %v", models, err)
	}
	c, err := chat.Start(ctx, client, signer, "acme", "ada@example.com")
	if err != nil || c.Conversation != "a91e04c2b7d1" {
		t.Fatalf("chat %+v %v", c, err)
	}
	first, err := c.Send(ctx, "support", "Where is order 7?")
	if err != nil || first.OutputText() != "Order 7 shipped." {
		t.Fatalf("first %+v %v", first, err)
	}
	var deltas []string
	second, err := c.Stream(ctx, "support", "And order 8?", func(text string) { deltas = append(deltas, text) })
	if err != nil || second == nil || second.Status != "completed" {
		t.Fatalf("second %+v %v", second, err)
	}
	if strings.Join(deltas, "") != "Order 7 shipped." {
		t.Fatalf("deltas %q", deltas)
	}
	for _, path := range []string{"/v1/models", "/v1/conversations"} {
		if keys := f.keys[path]; len(keys) != 1 || keys[0] != string(read) {
			t.Fatalf("%s wasn't sent the read token", path)
		}
	}
	turns := f.keys["/v1/responses"]
	if len(turns) != 2 || turns[0] == turns[1] || turns[0] == string(read) {
		t.Fatalf("the turns didn't each get a fresh key: %d keys", len(turns))
	}
	if first.ID == second.ID {
		t.Fatalf("two turns share id %s", first.ID)
	}
	for i, key := range turns {
		claims, err := f.verifier.Verify(key)
		if err != nil || claims.Session != "a91e04c2b7d1" || claims.Tenant != "acme" || claims.Subject != "ada@example.com" {
			t.Fatalf("turn %d claims %+v %v", i, claims, err)
		}
	}
	if f.bodies[0]["input"] != "Where is order 7?" || f.bodies[0]["model"] != "support" {
		t.Fatalf("body %v", f.bodies[0])
	}
}

func TestTurnKeyReturnsTheResponseID(t *testing.T) {
	_, signer, url := newFakeDive(t)
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com", Scopes: token.ChatScopes})
	if err != nil {
		t.Fatal(err)
	}
	client := chat.NewOpenAI(url, read)
	key, turnID, err := chat.TurnKey(signer, token.TurnClaims{Session: "a91e04c2b7d1", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	params := responses.ResponseNewParams{
		Model:        "support",
		Input:        responses.ResponseNewParamsInputUnion{OfString: openai.String("Hello")},
		Conversation: responses.ResponseNewParamsConversationUnion{OfString: openai.String("a91e04c2b7d1")},
	}
	response, err := client.Responses.New(context.Background(), params, key)
	if err != nil || response.ID != turnID {
		t.Fatalf("response %+v %v, want id %s", response, err, turnID)
	}
	if _, _, err := chat.TurnKey(signer, token.TurnClaims{Tenant: "acme", User: "ada@example.com"}); err == nil {
		t.Fatal("a turn key needs a session")
	}
}

func TestChatAgainstDiveServe(t *testing.T) {
	upstream := os.Getenv("DIVE_E2E_URL")
	if upstream == "" || os.Getenv("DIVE_E2E_CHAT") == "" {
		t.Skip("run through mise run e2e with DIVE_BIN set to a dive built from main")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	signer, err := token.DevSigner()
	if err != nil {
		t.Fatal(err)
	}
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com", Scopes: token.ChatScopes})
	if err != nil {
		t.Fatal(err)
	}
	client := chat.NewOpenAI(upstream, read)
	models, err := client.Models.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range models.Data {
		found = found || m.ID == "support"
	}
	if !found {
		t.Fatalf("models %+v", models.Data)
	}
	c, err := chat.Start(ctx, client, signer, "acme", "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	first, err := c.Send(ctx, "support", "Where is order 7?")
	if err != nil || first.Status != "completed" || first.OutputText() != "Order 7 shipped." {
		t.Fatalf("first %+v %v", first, err)
	}
	view, err := dive.NewClient(upstream).Wait(ctx, read, first.ID)
	if err != nil || view.Status != dive.StatusCompleted || view.SessionID != c.Conversation {
		t.Fatalf("the turn's run %+v %v", view, err)
	}
	var streamed strings.Builder
	second, err := c.Stream(ctx, "support", "And order 8?", func(text string) { streamed.WriteString(text) })
	if err != nil || second == nil || second.Status != "completed" || second.ID == first.ID {
		t.Fatalf("second %+v %v", second, err)
	}
	if streamed.String() != "Order 7 shipped." {
		t.Fatalf("streamed %q", streamed.String())
	}
}
