package assignment

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// Destination is where ReplyIn stores a reply to a sender registered in
// another Project: that Project's store, the original's ID with its own
// Project before it as the ref, and the sender's repos.
type Destination struct {
	Store Store
	Ref   string
	Repos []string
}

// Reply stores the response and completes the holder's claim under the same
// lock as take, release and done. Delivery starts only after both writes.
func (s Store) Reply(id, actor, name, text string, requestedTitle *string) (Assignment, error) {
	return s.reply(id, actor, name, text, requestedTitle, nil)
}

// ReplyIn stores the response in another Project's store, then completes the
// holder's claim. Each write takes only its own store's lock, so two replies
// across Projects in opposite directions never wait for each other. A retry
// after a failure between the writes finds the stored reply by its ref and
// take revision.
func (s Store) ReplyIn(to Destination, id, actor, name, text string, requestedTitle *string) (Assignment, error) {
	return s.reply(id, actor, name, text, requestedTitle, &to)
}

func (s Store) reply(id, actor, name, text string, requestedTitle *string, to *Destination) (reply Assignment, err error) {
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
	// The session that marked the message done may still answer it.
	held := func(l Lifecycle) error {
		if l.State == StateDone && l.Done.Actor == actor {
			return nil
		}
		if l.Holder == nil || l.Holder.Actor != actor {
			return conflict("this session does not hold " + id)
		}
		return nil
	}
	if to != nil {
		return s.replyIn(*to, original, actor, Assignment{Title: titleText, Text: text, To: original.From, From: name, Repos: to.Repos, Refs: []string{to.Ref}}, held)
	}
	_, err = s.transition(id, func(l Lifecycle) (*Event, error) {
		if err := held(l); err != nil {
			return nil, err
		}
		var storeErr error
		answer := Assignment{Title: titleText, Text: text, To: original.From, From: name, Repos: original.Repos, Refs: []string{original.ID}, replyRevision: l.Revision}
		first, _ := strconv.Atoi(strings.TrimPrefix(original.ID, "ASSIGNMENT-"))
		reply, storeErr = s.storeReplyLocked(answer, first)
		if storeErr != nil || l.State == StateDone {
			return nil, storeErr
		}
		return &Event{Kind: EventDone, Actor: actor, Claim: l.Holder.Claim}, nil
	})
	return reply, err
}

// replyIn stores answer in the other store, then writes done on the original.
// The take revision read first must still hold when done is written; if the
// claim was released or taken again between the writes, the stored reply is
// left undelivered and the conflict names it.
func (s Store) replyIn(to Destination, original Assignment, actor string, answer Assignment, held func(Lifecycle) error) (Assignment, error) {
	if len(answer.Repos) == 0 || !validTags(answer.Repos, validRepo) || !replyRefPattern.MatchString(answer.Refs[0]) {
		return Assignment{}, invalidArguments("a reply in another Project needs valid repos and a <project>:ASSIGNMENT-n ref")
	}
	l, err := s.Lifecycle(original.ID)
	if err != nil {
		return Assignment{}, err
	}
	if err := held(l); err != nil {
		return Assignment{}, err
	}
	answer.replyRevision = l.Revision
	reply, err := to.Store.storeReply(answer, 0)
	if err != nil {
		return Assignment{}, err
	}
	_, err = s.transition(original.ID, func(now Lifecycle) (*Event, error) {
		if err := held(now); err != nil {
			return nil, err
		}
		if now.Revision != l.Revision {
			return nil, conflict(original.ID + " was taken again after the reply was stored as " + reply.ID)
		}
		if now.State == StateDone {
			return nil, nil
		}
		return &Event{Kind: EventDone, Actor: actor, Claim: now.Holder.Claim}, nil
	})
	return reply, err
}

// storeReply is storeReplyLocked under this store's lock.
func (s Store) storeReply(answer Assignment, after int) (Assignment, error) {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return Assignment{}, ioError("create assignments directory", err)
	}
	lock, err := filelock.Acquire(filepath.Join(s.dir, lockName), s.lock)
	if err != nil {
		return Assignment{}, &Error{Class: ClassIOError, Detail: "lock assignments"}
	}
	stored, err := s.storeReplyLocked(answer, after)
	if releaseErr := lock.Release(); releaseErr != nil && err == nil {
		return Assignment{}, ioError("release assignments lock after writing "+stored.ID, releaseErr)
	}
	return stored, err
}

// A message gets one reply: a reply already stored with the same ref, from an
// earlier reply or one a crash left before the done event, is returned when its
// title and text are the same and is a conflict otherwise. A take revision
// distinguishes a reply from a hand-written follow-up; only Assignments
// numbered after the given one are searched.
func (s Store) storeReplyLocked(answer Assignment, after int) (Assignment, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return Assignment{}, ioError("read assignments directory", err)
	}
	for _, entry := range entries {
		match := filePattern.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		number, _ := strconv.Atoi(match[1])
		if number <= after {
			continue
		}
		a, err := s.read(strings.TrimSuffix(entry.Name(), fileSuffix))
		if err != nil {
			return Assignment{}, err
		}
		if a.replyRevision > 0 && a.Refs[0] == answer.Refs[0] {
			if a.Text != answer.Text || a.Title != answer.Title {
				return Assignment{}, conflict("an earlier reply to " + answer.Refs[0] + " is already stored as " + a.ID)
			}
			return a, nil
		}
	}
	return s.addLocked(answer)
}
