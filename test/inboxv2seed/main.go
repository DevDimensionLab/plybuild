// Command inboxv2seed writes the data set of the ply-inbox-v2 acceptance
// test through the real store: <conversations> conversations from number
// <first> with <messages> messages each, alternating owner and agent
// messages. Message m of conversation c is msg_ <base>+(c-1)*1000+m+1, sent
// c-1 hours and m seconds after <start>. Without them <start> is
// 2026-01-01T00:00:00Z and <base> is 0.
//
//	inboxv2seed <inbox-directory> <project> <owner> <first> <conversations> <messages> [<start> <base>]
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/devdimensionlab/plybuild/internal/inbox"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "inboxv2seed:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 6 && len(args) != 8 {
		return fmt.Errorf("usage: inboxv2seed <inbox-directory> <project> <owner> <first> <conversations> <messages> [<start> <base>]")
	}
	start, base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 0
	if len(args) == 8 {
		var err error
		if start, err = time.Parse(time.RFC3339, args[6]); err != nil {
			return err
		}
		if base, err = strconv.Atoi(args[7]); err != nil {
			return err
		}
	}
	numbers := make([]int, 3)
	for i, arg := range args[3:6] {
		n, err := strconv.Atoi(arg)
		if err != nil {
			return err
		}
		numbers[i] = n
	}
	first, conversations, messages := numbers[0], numbers[1], numbers[2]
	store, err := inbox.OpenConversations(args[0], args[1], args[2])
	if err != nil {
		return err
	}
	title, source, provider := "Svar", "claude.stop_hook", "claude"
	for c := first - 1; c < first-1+conversations; c++ {
		for m := 0; m < messages; m++ {
			req := inbox.MessagePutRequest{
				Kind: inbox.MessagePutRequestKindV2, ConversationID: fmt.Sprintf("conv_%032x", c+1), MessageID: fmt.Sprintf("msg_%032x", base+c*1000+m+1),
				Direction: inbox.DirectionOwner, SentAtUTC: start.UTC().Add(time.Duration(c)*time.Hour + time.Duration(m)*time.Second).Format(time.RFC3339),
				Text: fmt.Sprintf("Melding %d i samtale %d med litt tekst, som et vanlig spørsmål til agenten.", m, c), WriteKind: inbox.WriteKindImport,
			}
			if m%2 == 1 {
				req.Direction, req.Title, req.AnswerSource, req.Provider = inbox.DirectionAgent, &title, &source, &provider
			}
			if _, err := store.PutMessage(req); err != nil {
				return fmt.Errorf("conversation %d message %d: %w", c, m, err)
			}
		}
	}
	return nil
}
