// Package chat is an example app that chats with dive serve's agents
// through the official OpenAI Go library, github.com/openai/openai-go.
// dive serve answers the OpenAI models, conversations and responses
// endpoints, so the library works unchanged: [NewOpenAI] points it at
// dive serve with a read token as its default API key, and [TurnKey]
// gives each turn its own API key, a fresh turn token naming the
// conversation.
//
// It is a module of its own, so dive-go itself doesn't depend on
// openai-go. The chat command is a terminal chat built on it.
package chat

import (
	"context"
	"strings"

	"github.com/loon-rocks/dive-go/token"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/conversations"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

// NewOpenAI returns an OpenAI client for the dive serve at diveURL. Its
// default API key is read, a read token whose scopes include
// [token.ScopeModelsRead] and [token.ScopeConversationsWrite], such as
// one with [token.ChatScopes]. That key serves Models.List and
// Conversations.New; every Responses call needs its own key from
// [TurnKey].
func NewOpenAI(diveURL string, read token.Token, opts ...option.RequestOption) openai.Client {
	base := strings.TrimRight(diveURL, "/") + "/v1/"
	return openai.NewClient(append([]option.RequestOption{option.WithBaseURL(base), option.WithAPIKey(string(read))}, opts...)...)
}

// TurnKey mints a turn token with [token.Signer.Turn] and returns it as
// a request option that replaces the client's API key for one request,
// with the turn's id. Pass the option to exactly one Responses.New or
// Responses.NewStreaming call in the conversation c.Session, and call
// TurnKey again for the next turn. The turn's id is the id of the
// Response and of the turn's run, so [dive.Client.Wait] and
// [dive.Client.Entries] follow it with a read token.
//
// [dive.Client.Wait]: https://pkg.go.dev/github.com/loon-rocks/dive-go#Client.Wait
// [dive.Client.Entries]: https://pkg.go.dev/github.com/loon-rocks/dive-go#Client.Entries
func TurnKey(signer *token.Signer, c token.TurnClaims) (option.RequestOption, string, error) {
	tok, turnID, err := signer.Turn(c)
	if err != nil {
		return nil, "", err
	}
	return option.WithAPIKey(string(tok)), turnID, nil
}

// Chat is one conversation with dive serve's agents, for one tenant and
// user.
type Chat struct {
	// OpenAI is the client from [NewOpenAI].
	OpenAI openai.Client

	// Signer mints a turn token for each message.
	Signer *token.Signer

	// Tenant and User are the claims of each turn token. They must be the
	// tenant and sub of the read token that started the conversation.
	Tenant, User string

	// Conversation is the conversation's id.
	Conversation string
}

// Start starts a conversation with Conversations.New and returns a Chat
// in it.
func Start(ctx context.Context, client openai.Client, signer *token.Signer, tenant, user string) (*Chat, error) {
	conv, err := client.Conversations.New(ctx, conversations.ConversationNewParams{})
	if err != nil {
		return nil, err
	}
	return &Chat{OpenAI: client, Signer: signer, Tenant: tenant, User: user, Conversation: conv.ID}, nil
}

func (c *Chat) params(model, text string) responses.ResponseNewParams {
	return responses.ResponseNewParams{
		Model:        model,
		Input:        responses.ResponseNewParamsInputUnion{OfString: openai.String(text)},
		Conversation: responses.ResponseNewParamsConversationUnion{OfString: openai.String(c.Conversation)},
	}
}

// Send sends text to the agent named model as the next turn, waits for
// the turn to end, and returns the Response. A failed turn is a Response
// with status failed, not an error.
func (c *Chat) Send(ctx context.Context, model, text string) (*responses.Response, error) {
	key, _, err := TurnKey(c.Signer, token.TurnClaims{Session: c.Conversation, Tenant: c.Tenant, User: c.User})
	if err != nil {
		return nil, err
	}
	return c.OpenAI.Responses.New(ctx, c.params(model, text), key)
}

// Stream sends text to the agent named model as the next turn, calls
// delta with each piece of the reply as the model writes it, and returns
// the finished Response.
func (c *Chat) Stream(ctx context.Context, model, text string, delta func(string)) (*responses.Response, error) {
	key, _, err := TurnKey(c.Signer, token.TurnClaims{Session: c.Conversation, Tenant: c.Tenant, User: c.User})
	if err != nil {
		return nil, err
	}
	stream := c.OpenAI.Responses.NewStreaming(ctx, c.params(model, text), key)
	defer stream.Close()
	var final *responses.Response
	for stream.Next() {
		event := stream.Current()
		switch event.Type {
		case "response.output_text.delta":
			if delta != nil {
				delta(event.Delta)
			}
		case "response.completed", "response.failed":
			response := event.Response
			final = &response
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return final, nil
}
