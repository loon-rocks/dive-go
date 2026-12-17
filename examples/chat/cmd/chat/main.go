// Chat is a terminal chat with an agent on dive serve, through the
// OpenAI Go library.
//
// Usage:
//
//	chat [-dive url] [-model agent] [-tenant t] [-user u]
//
// It lists the agents dive serve offers as models, starts a conversation,
// and sends each line read from standard input as a turn to the agent
// named by -model, printing the reply as it streams. url is DIVE_URL or
// http://127.0.0.1:8081 by default, and the agent the first model listed.
// Tokens are signed with the development key, so run dive serve with
// --dev-key.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/loon-rocks/dive-go/examples/chat"
	"github.com/loon-rocks/dive-go/token"
)

func main() {
	log.SetFlags(0)
	diveURL := os.Getenv("DIVE_URL")
	if diveURL == "" {
		diveURL = "http://127.0.0.1:8081"
	}
	flag.StringVar(&diveURL, "dive", diveURL, "dive serve URL")
	model := flag.String("model", "", "agent to chat with")
	tenant := flag.String("tenant", "acme", "tenant")
	user := flag.String("user", "ada@example.com", "user")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, diveURL, *model, *tenant, *user); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func run(ctx context.Context, diveURL, model, tenant, user string) error {
	signer, err := token.DevSigner()
	if err != nil {
		return err
	}
	read, err := signer.Reader(token.ReadClaims{Tenant: tenant, User: user, Scopes: token.ChatScopes})
	if err != nil {
		return err
	}
	client := chat.NewOpenAI(diveURL, read)
	if model == "" {
		models, err := client.Models.List(ctx)
		if err != nil {
			return err
		}
		if len(models.Data) == 0 {
			return errors.New("dive serve offers no agents")
		}
		model = models.Data[0].ID
	}
	c, err := chat.Start(ctx, client, signer, tenant, user)
	if err != nil {
		return err
	}
	fmt.Printf("chatting with %s in conversation %s\n> ", model, c.Conversation)
	lines := bufio.NewScanner(os.Stdin)
	for lines.Scan() {
		response, err := c.Stream(ctx, model, lines.Text(), func(text string) { fmt.Print(text) })
		if err != nil {
			return err
		}
		if response != nil && response.Status == "failed" {
			fmt.Printf("the turn failed: %s", response.Error.Message)
		}
		fmt.Print("\n> ")
	}
	return lines.Err()
}
