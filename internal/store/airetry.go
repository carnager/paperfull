package store

import "context"

// Documents whose AI suggestion failed (Ollama busy or not running) carry a
// note in ai_retry saying which fields the AI may still fill in and what
// they were when the document was added. A field is only changed if it
// still has that value, so nothing a person typed in is overwritten.

type AIRetry struct {
	ID   int64
	Data string
}

// AIRetries lists documents waiting for another try, oldest first.
func (s *Store) AIRetries(ctx context.Context) ([]AIRetry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, ai_retry FROM documents WHERE ai_retry != '' AND deleted = '' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AIRetry
	for rows.Next() {
		var r AIRetry
		if err := rows.Scan(&r.ID, &r.Data); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) SetAIRetry(ctx context.Context, id int64, data string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE documents SET ai_retry=? WHERE id=?`, data, id)
	return err
}

// AIApply is a late AI answer. Each part is applied only while the document
// is in the inbox and the field still holds its *Was value.
type AIApply struct {
	SetSender           bool
	SenderWas, SenderID *int64
	NewSender           string // a sender that doesn't exist yet (SenderID nil)

	SetType         bool
	TypeWas, TypeID *int64
	NewType         string

	Title, TitleWas     string // Title "" = leave it
	Created, CreatedWas string
}

// ApplyAI applies a late AI answer and clears the retry note. It reports
// whether anything changed.
func (s *Store) ApplyAI(ctx context.Context, id int64, a AIApply) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	changed := false
	exec := func(q string, args ...any) error {
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed = true
		}
		return nil
	}
	const cond = ` WHERE id=? AND inbox=1 AND deleted='' AND `
	if a.SetSender {
		if err := exec(`UPDATE documents SET correspondent_id=?, suggested_sender=?`+cond+`correspondent_id IS ? AND suggested_sender=''`,
			nullable(a.SenderID), a.NewSender, id, nullable(a.SenderWas)); err != nil {
			return false, err
		}
	}
	if a.SetType {
		if err := exec(`UPDATE documents SET document_type_id=?, suggested_type=?`+cond+`document_type_id IS ? AND suggested_type=''`,
			nullable(a.TypeID), a.NewType, id, nullable(a.TypeWas)); err != nil {
			return false, err
		}
	}
	if a.Title != "" {
		if err := exec(`UPDATE documents SET title=?`+cond+`title=?`, a.Title, id, a.TitleWas); err != nil {
			return false, err
		}
	}
	if a.Created != "" && ValidDate(a.Created) {
		if err := exec(`UPDATE documents SET created=?`+cond+`created=?`, a.Created, id, a.CreatedWas); err != nil {
			return false, err
		}
	}
	if changed {
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET modified=? WHERE id=?`, nowStr(), id); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE documents SET ai_retry='' WHERE id=?`, id); err != nil {
		return false, err
	}
	return changed, tx.Commit()
}

// InboxTitle is a document in the inbox with its title and file name.
type InboxTitle struct {
	ID                  int64
	Title, OriginalName string
	AIRetry             string
}

// InboxTitles lists the documents in the inbox (not in the trash).
func (s *Store) InboxTitles(ctx context.Context) ([]InboxTitle, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, title, original_name, ai_retry FROM documents WHERE inbox=1 AND deleted='' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxTitle
	for rows.Next() {
		var t InboxTitle
		if err := rows.Scan(&t.ID, &t.Title, &t.OriginalName, &t.AIRetry); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
