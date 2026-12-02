package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestMergeEntity(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rechnung, _ := s.CreateEntity(ctx, KindDocumentType, Entity{Name: "Rechnung"})
	rechnungen, _ := s.CreateEntity(ctx, KindDocumentType, Entity{Name: "Rechnungen"})
	paid, _ := s.CreateEntity(ctx, KindTag, Entity{Name: "paid"})
	bezahlt, _ := s.CreateEntity(ctx, KindTag, Entity{Name: "bezahlt"})
	a, _ := s.InsertDocument(ctx, NewDocument{Title: "A", Content: "Strom", Created: "2024-01-01", Checksum: "a", DocumentTypeID: &rechnung, TagIDs: []int64{paid}})
	b, _ := s.InsertDocument(ctx, NewDocument{Title: "B", Content: "Gas", Created: "2024-01-01", Checksum: "b", DocumentTypeID: &rechnungen, TagIDs: []int64{paid, bezahlt}})
	c, _ := s.InsertDocument(ctx, NewDocument{Title: "C", Content: "Wasser", Created: "2024-01-01", Checksum: "c", DocumentTypeID: &rechnungen, TagIDs: []int64{bezahlt}})

	ids, err := s.MergeEntity(ctx, KindDocumentType, rechnungen, rechnung)
	if err != nil || len(ids) != 2 {
		t.Fatalf("merge types: %v %v", ids, err)
	}
	for _, id := range []int64{a, b, c} {
		if d, _ := s.GetDocument(ctx, id); d.DocumentType == nil || d.DocumentType.ID != rechnung {
			t.Errorf("doc %d: type %+v", id, d.DocumentType)
		}
	}
	if _, err := s.GetEntity(ctx, KindDocumentType, rechnungen); err != ErrNotFound {
		t.Error("merged type should be gone")
	}
	if res, _ := s.Search(ctx, SearchOptions{Query: "type:Rechnung"}); res.Total != 3 {
		t.Errorf("search after merge: %d", res.Total)
	}

	// b has both tags: it keeps one, not two of the same.
	if _, err := s.MergeEntity(ctx, KindTag, bezahlt, paid); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{a, b, c} {
		if d, _ := s.GetDocument(ctx, id); len(d.Tags) != 1 || d.Tags[0].ID != paid {
			t.Errorf("doc %d: tags %+v", id, d.Tags)
		}
	}

	if _, err := s.MergeEntity(ctx, KindTag, paid, paid); err == nil {
		t.Error("merging into itself should fail")
	}
	if _, err := s.MergeEntity(ctx, KindTag, 999, paid); err != ErrNotFound {
		t.Errorf("unknown: %v", err)
	}
}

func TestSimilarIgnoresLostUmlauts(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.CreateEntity(ctx, KindCorrespondent, Entity{Name: "Ev. Kindertagesstätten gGmbH"})
	if e, ok := s.FindSimilarEntity(ctx, KindCorrespondent, "Ev. Kindertagesstatten"); !ok || e.Name != "Ev. Kindertagesstätten gGmbH" {
		t.Errorf("umlaut lost by OCR should still match: %v %v", e, ok)
	}
}
