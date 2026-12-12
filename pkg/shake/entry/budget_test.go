package entry

import (
	"strings"
	"testing"
	"testing/synctest"
)

func TestPayloadBudgetBlocksUntilAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBudget(4096)
		e := &Entry{Argv: []string{"SET", "k", strings.Repeat("x", 8192)}}
		b.Reserve(e)
		next := &Entry{Transaction: []*Entry{
			{Argv: []string{strings.Repeat("a", 2048)}},
			{Argv: []string{strings.Repeat("b", 2048)}},
		}}
		ch := make(chan *Entry, 1)
		go b.Send(ch, next)
		synctest.Wait()
		if len(ch) != 0 {
			t.Fatal("queue accepted a second large payload")
		}
		e.Acknowledge()
		(<-ch).Acknowledge()
		if b.used != 0 {
			t.Fatal("budget not released")
		}
	})
}
