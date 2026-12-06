package campaign

import (
	"sort"
	"time"
)

type BoardPR struct {
	Number       int    `json:"number"`
	Head         string `json:"head"`
	CI           string `json:"ci"`
	Review       string `json:"review"`
	Mergeability string `json:"mergeability"`
	Merged       bool   `json:"merged"`
	Closed       bool   `json:"closed"`
}
type BoardCard struct {
	SessionID string    `json:"session_id"`
	Column    string    `json:"column"`
	Activity  string    `json:"activity"`
	Reason    string    `json:"reason"`
	PRs       []BoardPR `json:"prs"`
}
type BoardTransition struct {
	At        time.Time `json:"at"`
	SessionID string    `json:"session_id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Reason    string    `json:"reason"`
	PRs       []BoardPR `json:"prs"`
}
type BoardAudit struct {
	ObservedAt  time.Time         `json:"observed_at"`
	Counts      map[string]int    `json:"counts"`
	Working     map[string]int    `json:"working"`
	Cards       []BoardCard       `json:"cards"`
	Transitions []BoardTransition `json:"transitions"`
}

func (b *BoardAudit) Observe(now time.Time, cards []BoardCard) {
	prev := map[string]BoardCard{}
	for _, c := range b.Cards {
		prev[c.SessionID] = c
	}
	b.Counts = map[string]int{}
	b.Working = map[string]int{}
	sort.Slice(cards, func(i, j int) bool { return cards[i].SessionID < cards[j].SessionID })
	for _, c := range cards {
		b.Counts[c.Column]++
		if c.Activity == "active" {
			b.Working[c.Column]++
		}
		if old, ok := prev[c.SessionID]; ok && old.Column != c.Column {
			b.Transitions = append(b.Transitions, BoardTransition{At: now, SessionID: c.SessionID, From: old.Column, To: c.Column, Reason: c.Reason, PRs: c.PRs})
		}
	}
	if len(b.Transitions) > 500 {
		b.Transitions = b.Transitions[len(b.Transitions)-500:]
	}
	b.ObservedAt = now
	b.Cards = cards
}
