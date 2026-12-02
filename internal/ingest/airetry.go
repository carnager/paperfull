package ingest

import (
	"context"
	"encoding/json"
	"time"

	"paperfull/internal/store"
)

// When the AI doesn't answer while a document is added (Ollama busy with
// another program, restarting, not running), the document is stored with
// the usual guesses and the AI is asked again later, once paperfull has
// nothing else to do.

// aiRetry is what the AI may still fill in, and what was used instead.
type aiRetry struct {
	Sender    bool   `json:"sender,omitempty"`
	SenderWas *int64 `json:"sender_was,omitempty"`
	Type      bool   `json:"type,omitempty"`
	TypeWas   *int64 `json:"type_was,omitempty"`
	Title     bool   `json:"title,omitempty"`
	TitleWas  string `json:"title_was,omitempty"`
	Date      bool   `json:"date,omitempty"`
	DateWas   string `json:"date_was,omitempty"`
}

// AIRetryEvery is how often waiting documents are tried again.
var AIRetryEvery = 2 * time.Minute

func (in *Ingester) retryAILoop(ctx context.Context) {
	tick := time.NewTicker(AIRetryEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			in.RetryAI(ctx)
		}
	}
}

// busy reports whether files are waiting or being worked on. Retries wait
// for that, so they don't slow down new documents.
func (in *Ingester) busy() bool {
	if len(in.queue) > 0 {
		return true
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, t := range in.tasks {
		if t.Status == StatusQueued || t.Status == StatusProcessing {
			return true
		}
	}
	return false
}

// RetryAI asks the AI again about documents it didn't answer for. It stops
// at the first failure (the AI is probably still busy) and when new files
// come in. It returns how many documents were done.
func (in *Ingester) RetryAI(ctx context.Context) int {
	model := in.conf().LLM
	if model == nil || in.busy() {
		return 0
	}
	list, err := in.store.AIRetries(ctx)
	if err != nil {
		in.log.Error("listing documents waiting for the AI", "err", err)
		return 0
	}
	done := 0
	for _, r := range list {
		if ctx.Err() != nil || in.busy() {
			break
		}
		d, err := in.store.GetDocument(ctx, r.ID)
		if err != nil {
			continue
		}
		var want aiRetry
		if !d.Inbox || json.Unmarshal([]byte(r.Data), &want) != nil {
			// Already reviewed: what the person chose stands.
			in.store.SetAIRetry(ctx, r.ID, "")
			continue
		}
		s, sid, tid, err := in.aiSuggest(ctx, model, d.Content, false)
		if err != nil {
			in.log.Info("AI still not answering, trying again later", "waiting", len(list)-done, "err", err)
			break
		}
		a := store.AIApply{}
		if want.Sender && s.Sender != "" {
			a.SetSender, a.SenderWas, a.SenderID = true, want.SenderWas, sid
			if sid == nil {
				a.NewSender = s.Sender
			}
		}
		if want.Type && s.Type != "" {
			a.SetType, a.TypeWas, a.TypeID = true, want.TypeWas, tid
			if tid == nil {
				a.NewType = s.Type
			}
		}
		if want.Title && s.Title != "" {
			a.Title, a.TitleWas = s.Title, want.TitleWas
		}
		if want.Date && s.Date != "" {
			a.Created, a.CreatedWas = s.Date, want.DateWas
		}
		changed, err := in.store.ApplyAI(ctx, r.ID, a)
		if err != nil {
			in.log.Error("saving late AI suggestion", "id", r.ID, "err", err)
			break
		}
		done++
		in.log.Info("AI suggestion added later", "id", r.ID, "changed", changed)
		if changed && pathFields(a) {
			// File names can contain title, date, sender and type.
			if err := in.Relocate(ctx, r.ID); err != nil {
				in.log.Warn("renaming files after AI suggestion", "id", r.ID, "err", err)
			}
		}
	}
	return done
}

func pathFields(a store.AIApply) bool {
	return a.Title != "" || a.Created != "" || a.SetSender || a.SetType
}
