package backlog

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
)

const (
	ClassQueueConflict = "backlog_queue_conflict"
	// QueueKind is the kind of ply backlog queue list --format json.
	QueueKind = "BacklogQueue@1"
	// QueueItemsInWork is how many queued items an agent can have in work.
	QueueItemsInWork = 2
)

type QueueEntry struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Next      bool   `json:"next"`
	Startable bool   `json:"startable"`
}

type QueueInWork struct {
	ID    string `json:"id"`
	Agent string `json:"agent"`
}

type Queue struct {
	Items   []QueueEntry  `json:"items"`
	InWork  []QueueInWork `json:"in_work"`
	Invalid []InvalidFile `json:"invalid"`
	// uncertain names, per agent, an unreadable file that may hold a queued
	// item of that agent; the key "" is a file that may hold anyone's.
	uncertain map[string]InvalidFile
}

func (q Queue) Next(agent string) (string, bool) {
	for _, entry := range q.Items {
		if entry.Next && entry.Agent == agent {
			return entry.ID, true
		}
	}
	return "", false
}

func (q Queue) Has(agent string) bool {
	for _, entry := range q.Items {
		if entry.Agent == agent {
			return true
		}
	}
	return false
}

func (q Queue) Startable(agent, id string) bool {
	return slices.ContainsFunc(q.Items, func(entry QueueEntry) bool {
		return entry.ID == id && entry.Agent == agent && entry.Startable
	})
}

func (q Queue) Full(agent string) bool { return q.inWorkCount(agent) >= QueueItemsInWork }

func (q Queue) inWorkCount(agent string) int {
	n := 0
	for _, entry := range q.InWork {
		if entry.Agent == agent {
			n++
		}
	}
	return n
}

// Uncertain names the unreadable file that may hold a queued item of agent.
func (q Queue) Uncertain(agent string) (InvalidFile, bool) {
	if file, found := q.uncertain[""]; found {
		return file, true
	}
	file, found := q.uncertain[agent]
	return file, found
}

var queueRank = regexp.MustCompile(`^-?[0-9]+(/[1-9][0-9]*)?$`)

func validQueueRank(rank string) bool { return rank == "" || queueRank.MatchString(rank) }

type queuedItem struct {
	Item
	rank *big.Rat
}

func queued(items []Item) []queuedItem {
	var queue []queuedItem
	for _, item := range items {
		if item.Status != StatusOpen || item.QueueRank == "" {
			continue
		}
		if rank, ok := new(big.Rat).SetString(item.QueueRank); ok {
			queue = append(queue, queuedItem{item, rank})
		}
	}
	sort.SliceStable(queue, func(i, j int) bool {
		if order := queue[i].rank.Cmp(queue[j].rank); order != 0 {
			return order < 0
		}
		return queue[i].ID < queue[j].ID
	})
	return queue
}

// queuedAgent gives "" when the agent is unknown too.
func (s Store) queuedAgent(file string) (agent string, mayBeQueued bool) {
	var fields map[string]json.RawMessage
	contents, err := os.ReadFile(filepath.Join(s.dir, file))
	if err != nil || json.Unmarshal(contents, &fields) != nil {
		return "", true
	}
	var status Status
	if json.Unmarshal(fields["status"], &status) == nil && status == StatusDone {
		return "", false
	}
	if rank := string(fields["queue_rank"]); rank == "" || rank == `""` || rank == "null" {
		return "", false
	}
	if json.Unmarshal(fields["agent"], &agent) != nil || validateRequiredAgent(agent) != nil {
		return "", true
	}
	return agent, true
}

// QueueFacts reads the items a question to the owner waits on and the items
// in work. The queue calls it while it holds the backlog lock.
type QueueFacts func() (waiting, inWork map[string]bool, err error)

func (s Store) Queue(facts QueueFacts) (Queue, error) {
	queue, release, err := s.HoldQueue(facts)
	release()
	return queue, err
}

// HoldQueue reads the queue and keeps the backlog lock until release is called.
func (s Store) HoldQueue(facts QueueFacts) (Queue, func(), error) {
	queue := Queue{Items: []QueueEntry{}, InWork: []QueueInWork{}, Invalid: []InvalidFile{}, uncertain: map[string]InvalidFile{}}
	release := func() {}
	if err := s.checkDirectory(); err != nil {
		return queue, release, err
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return queue, release, nil
	}
	unlock, err := s.lock()
	if err != nil {
		return queue, release, err
	}
	var waiting, inWork map[string]bool
	if facts != nil {
		if waiting, inWork, err = facts(); err != nil {
			unlock()
			return queue, release, err
		}
	}
	items, invalid, err := s.ReadAll()
	if err != nil {
		unlock()
		return queue, release, err
	}
	queue.Invalid = invalid
	for _, file := range invalid {
		if agent, possible := s.queuedAgent(file.File); possible {
			if _, found := queue.uncertain[agent]; !found {
				queue.uncertain[agent] = file
			}
		}
	}
	open := make(map[string]bool, len(items))
	waits := make([]*Wait, 0, len(items))
	for _, item := range items {
		open[item.ID] = item.Status == StatusOpen
		waits = append(waits, item.WaitsOn)
	}
	elsewhere := s.OpenElsewhere(waits)
	var free []queuedItem
	for _, item := range queued(items) {
		if isInWork(inWork[item.ID], waiting[item.ID]) {
			queue.InWork = append(queue.InWork, QueueInWork{ID: item.ID, Agent: item.Agent})
			continue
		}
		free = append(free, item)
	}
	hasNext := map[string]bool{}
	for _, item := range free {
		entry := QueueEntry{ID: item.ID, Agent: item.Agent}
		_, uncertain := queue.Uncertain(item.Agent)
		inWork := queue.inWorkCount(item.Agent)
		if item.Agent != "" && !uncertain && inWork < QueueItemsInWork && !waiting[item.ID] && !item.WaitsOn.Open(open, elsewhere) {
			entry.Startable = inWork > 0 || !hasNext[item.Agent]
			entry.Next, hasNext[item.Agent] = !hasNext[item.Agent], true
		}
		queue.Items = append(queue.Items, entry)
	}
	return queue, unlock, nil
}

func (s Store) QueueAdd(id string) (Item, error) {
	return s.setQueueRank(id, func(item Item, queue []queuedItem) (string, error) {
		if item.Status != StatusOpen {
			return "", queueConflict("item " + id + " is done; only an open item has a place in the queue")
		}
		return keepOrLast(item, queue), nil
	})
}

// QueueAddIfOpen puts an open item without a place last in the queue. An
// item with a place keeps it, and a done or missing item is skipped.
func (s Store) QueueAddIfOpen(id string) error {
	_, err := s.setQueueRank(id, func(item Item, queue []queuedItem) (string, error) {
		if item.Status != StatusOpen {
			return item.QueueRank, nil
		}
		return keepOrLast(item, queue), nil
	})
	var failure *Error
	if errors.As(err, &failure) && failure.Class == ClassItemNotFound {
		return nil
	}
	return err
}

func keepOrLast(item Item, queue []queuedItem) string {
	if item.QueueRank != "" {
		return item.QueueRank
	}
	if len(queue) == 0 {
		return "1"
	}
	return wholeAbove(queue[len(queue)-1].rank)
}

func (s Store) QueueRemove(id string) (Item, error) {
	return s.setQueueRank(id, func(Item, []queuedItem) (string, error) { return "", nil })
}

func (s Store) QueueMove(id, neighbour string, after bool) (Item, error) {
	if !itemID.MatchString(neighbour) || neighbour == id {
		return Item{}, invalidArguments("the neighbour must be another item id")
	}
	return s.setQueueRank(id, func(item Item, queue []queuedItem) (string, error) {
		place, others := -1, queue[:0:0]
		for i, entry := range queue {
			if entry.ID == id {
				place = i
				continue
			}
			others = append(others, entry)
		}
		if place < 0 {
			return "", queueConflict("item " + id + " is not in the queue")
		}
		target := -1
		for i, entry := range others {
			if entry.ID == neighbour {
				target = i
			}
		}
		if target < 0 {
			return "", queueConflict("item " + neighbour + " is not in the queue")
		}
		if after {
			target++
		}
		switch {
		case target == place:
			return item.QueueRank, nil
		case target == 0:
			return wholeBelow(others[0].rank), nil
		case target == len(others):
			return wholeAbove(others[target-1].rank), nil
		}
		middle := new(big.Rat).Add(others[target-1].rank, others[target].rank)
		return middle.Quo(middle, big.NewRat(2, 1)).RatString(), nil
	})
}

func wholeAbove(rank *big.Rat) string {
	whole := new(big.Int).Div(rank.Num(), rank.Denom())
	return whole.Add(whole, big.NewInt(1)).String()
}

func wholeBelow(rank *big.Rat) string {
	whole := new(big.Int).Div(rank.Num(), rank.Denom())
	if rank.IsInt() {
		whole.Sub(whole, big.NewInt(1))
	}
	return whole.String()
}

func (s Store) setQueueRank(id string, place func(item Item, queue []queuedItem) (string, error)) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	finishWrite, err := s.lockItemWrite()
	if err != nil {
		return Item{}, err
	}
	defer finishWrite()
	item, err := s.read(id)
	if err != nil {
		return item, err
	}
	items, _, err := s.ReadAll()
	if err != nil {
		return Item{}, err
	}
	rank, err := place(item, queued(items))
	if err != nil || rank == item.QueueRank {
		return item, err
	}
	item.QueueRank = rank
	return item, s.write(item)
}

func queueConflict(detail string) error { return &Error{Class: ClassQueueConflict, Detail: detail} }
