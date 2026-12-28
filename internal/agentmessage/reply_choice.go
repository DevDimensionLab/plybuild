package agentmessage

import (
	"crypto/rand"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/assignment"
)

const choiceReplyPrefix = "PLYAPP_REPLY_V1\n" + `{"id":"`

var choiceReplyHeader = regexp.MustCompile("^" + regexp.QuoteMeta(choiceReplyPrefix) + `q[a-z2-7]{1,30}","question":`)

func SameChoiceReplyText(stored, requested string) bool {
	storedHeader := choiceReplyHeader.FindStringIndex(stored)
	requestedHeader := choiceReplyHeader.FindStringIndex(requested)
	return storedHeader != nil && requestedHeader != nil && stored[storedHeader[1]:] == requested[requestedHeader[1]:]
}

// ChoiceReply builds the whole canonical PLYAPP_REPLY_V1 answer that plyapp parses.
func ChoiceReply(question string, choices []string) (string, error) {
	if len(choices) < 2 || len(choices) > 4 {
		return "", invalidChoiceReply("--choice must be given two to four times")
	}
	if !validChoiceText(question, 240) {
		return "", invalidChoiceReply("--question must contain 1 to 240 Unicode characters without surrounding whitespace, control characters or invalid Unicode")
	}
	options := make([]string, len(choices))
	for i, choice := range choices {
		if !validChoiceText(choice, 120) {
			return "", invalidChoiceReply(fmt.Sprintf("--choice %d must contain 1 to 120 Unicode characters without surrounding whitespace, control characters or invalid Unicode", i+1))
		}
		if slices.Contains(choices[:i], choice) {
			return "", invalidChoiceReply("--choice values must be distinct")
		}
		options[i] = quoteChoiceText(choice)
	}

	// These field limits also keep "Question: …\nAnswer: …" below 4000 scalars.
	id := "q" + strings.ToLower(rand.Text())
	reply := choiceReplyPrefix +
		id + `","question":` + quoteChoiceText(question) + `,"options":[` + strings.Join(options, ",") + "]}\n" +
		"END_PLYAPP_REPLY_V1"
	if len(reply) > 1600 {
		return "", invalidChoiceReply("reply with choices must be at most 1600 UTF-8 bytes")
	}
	return reply, nil
}

func validChoiceText(text string, max int) bool {
	if text == "" || utf8.RuneCountInString(text) > max {
		return false
	}
	if strings.TrimFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || r == '\ufeff' // ECMAScript trim includes BOM.
	}) != text {
		return false
	}
	for _, r := range text {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return false
		}
	}
	return true
}

var choiceJSONEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func quoteChoiceText(text string) string {
	// Validated text needs only these two escapes in JSON.stringify.
	return `"` + choiceJSONEscapes.Replace(text) + `"`
}

func invalidChoiceReply(detail string) error {
	return &assignment.Error{Class: assignment.ClassInvalidArguments, Detail: detail}
}
