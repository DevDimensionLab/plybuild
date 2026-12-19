package assignment

import (
	"os"
	"strconv"
	"strings"
)

// Reply stores the response and completes the holder's claim under the same
// lock as take, release and done. Delivery starts only after both writes.
func (s Store) Reply(id, actor, name, text string, requestedTitle *string) (reply Assignment, err error) {
	if err := checkTransition(s, id, 0); err != nil {
		return Assignment{}, err
	}
	original, err := s.Read(id)
	if err != nil {
		return Assignment{}, err
	}
	if original.To == "" {
		return Assignment{}, invalidArguments(id + " is not a message")
	}
	var titleText string
	if requestedTitle == nil {
		title := []rune("Svar: " + original.Title)
		titleText = string(title[:min(len(title), maxTitleRunes)])
	} else {
		titleText = *requestedTitle
	}
	if err := ValidateMessageContent(titleText, text); err != nil {
		return Assignment{}, invalidArguments(err.Error())
	}
	titleText = strings.TrimSpace(titleText)
	_, err = s.transition(id, func(l Lifecycle) (*Event, error) {
		if l.Holder == nil || l.Holder.Actor != actor {
			return nil, conflict("this session does not hold " + id)
		}
		var storeErr error
		reply, storeErr = s.storeReplyLocked(original, l.Revision, titleText, text, name)
		if storeErr != nil {
			return nil, storeErr
		}
		return &Event{Kind: EventDone, Actor: actor, Claim: l.Holder.Claim}, nil
	})
	return reply, err
}

// A crash can leave the reply on disk before the done event. Its original
// Assignment and take revision distinguish it from a hand-written follow-up.
func (s Store) storeReplyLocked(original Assignment, revision int, title, text, from string) (Assignment, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return Assignment{}, ioError("read assignments directory", err)
	}
	first, _ := strconv.Atoi(strings.TrimPrefix(original.ID, "ASSIGNMENT-"))
	for _, entry := range entries {
		match := filePattern.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		number, _ := strconv.Atoi(match[1])
		if number <= first {
			continue
		}
		a, err := s.read(strings.TrimSuffix(entry.Name(), fileSuffix))
		if err != nil {
			return Assignment{}, err
		}
		if a.replyRevision == revision && a.Refs[0] == original.ID {
			if a.Text != text || a.Title != title {
				return Assignment{}, conflict("an earlier reply to " + original.ID + " is already stored as " + a.ID)
			}
			return a, nil
		}
	}
	return s.addLocked(Assignment{Title: title, Text: text, To: original.From, From: from, Repos: original.Repos, Refs: []string{original.ID}, replyRevision: revision})
}
