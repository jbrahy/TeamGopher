package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProvenanceValidate(t *testing.T) {
	ok := []Provenance{
		{Project: "news-site", RunID: "20261025T1830Z-7", LeafID: "l12"},
		{Project: "a", RunID: "b", LeafID: "c"},
		{Project: "A.b_c-d", RunID: "r:1.2_3-4", LeafID: "Z9"},
		{Project: strings.Repeat("p", 64), RunID: strings.Repeat("r", 64), LeafID: strings.Repeat("l", 64)},
	}
	for _, p := range ok {
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	base := Provenance{Project: "news-site", RunID: "run1", LeafID: "l1"}
	bad := []struct {
		field string
		mut   func(p *Provenance)
	}{
		{"project", func(p *Provenance) { p.Project = "" }},
		{"project", func(p *Provenance) { p.Project = strings.Repeat("p", 65) }},
		{"project", func(p *Provenance) { p.Project = "-news" }},
		{"project", func(p *Provenance) { p.Project = "news site" }},
		{"project", func(p *Provenance) { p.Project = "news:site" }},
		{"project", func(p *Provenance) { p.Project = "news\n" }},
		{"project", func(p *Provenance) { p.Project = "n\u00e9ws" }},
		{"run_id", func(p *Provenance) { p.RunID = "" }},
		{"run_id", func(p *Provenance) { p.RunID = "run@1" }},
		{"run_id", func(p *Provenance) { p.RunID = strings.Repeat("r", 65) }},
		{"run_id", func(p *Provenance) { p.RunID = ":run" }},
		{"leaf_id", func(p *Provenance) { p.LeafID = "" }},
		{"leaf_id", func(p *Provenance) { p.LeafID = "l/1" }},
		{"leaf_id", func(p *Provenance) { p.LeafID = strings.Repeat("l", 65) }},
	}
	for _, c := range bad {
		p := base
		c.mut(&p)
		err := p.Validate()
		if err == nil {
			t.Errorf("%+v accepted", p)
			continue
		}
		if want := "provenance." + c.field + " is invalid"; err.Error() != want {
			t.Errorf("%+v: error %q, want %q", p, err, want)
		}
	}
}

func TestAddProvenanceIdempotent(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	markVerified(t, s, hash)
	p := Provenance{Project: "news-site", RunID: "run1", LeafID: "l1"}
	for i := 0; i < 2; i++ {
		if err := s.AddProvenance(ctx, hash, "go", 1, p, "store"); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	// The same triple from a generate job is the same record: the first source stays.
	if err := s.AddProvenance(ctx, hash, "go", 1, p, "generate"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ProvenanceOf(ctx, hash, "go", 1, 20)
	if err != nil || len(got) != 1 || got[0].Provenance != p || got[0].Source != "store" || got[0].RecordedAt.IsZero() {
		t.Fatalf("records: %+v %v", got, err)
	}
	if err := s.AddProvenance(ctx, hash, "go", 2, p, "store"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown rendering: %v", err)
	}
	if err := s.AddProvenance(ctx, hash, "go", 1, Provenance{Project: "x", RunID: "a@b", LeafID: "l"}, "store"); err == nil {
		t.Fatal("invalid provenance stored")
	}
	if err := s.AddProvenance(ctx, hash, "go", 1, p, "import"); err == nil {
		t.Fatal("unknown source stored")
	}
	if err := s.AddProvenance(ctx, "nothex", "go", 1, p, "store"); err == nil {
		t.Fatal("bad hash accepted")
	}
	if got, err := s.ProvenanceOf(ctx, hash, "go", 1, 20); err != nil || len(got) != 1 {
		t.Fatalf("after rejects: %+v %v", got, err)
	}
}

func TestProvenanceOfNewestFirstLimit(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	markVerified(t, s, hash)
	got, err := s.ProvenanceOf(ctx, hash, "go", 1, 20)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("none stored: %#v %v", got, err)
	}
	base := time.Now().Add(-time.Hour)
	for i, leaf := range []string{"l0", "l1", "l2", "l3"} {
		p := Provenance{Project: "proj", RunID: "run", LeafID: leaf}
		if err := s.AddProvenance(ctx, hash, "go", 1, p, "store"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.pool.Exec(ctx, `update rendering_provenance set recorded_at = $1 where leaf_id = $2`,
			base.Add(time.Duration(i)*time.Minute), leaf); err != nil {
			t.Fatal(err)
		}
	}
	got, err = s.ProvenanceOf(ctx, hash, "go", 1, 3)
	if err != nil || len(got) != 3 {
		t.Fatalf("limit 3: %+v %v", got, err)
	}
	for i, want := range []string{"l3", "l2", "l1"} {
		if got[i].LeafID != want {
			t.Fatalf("order: %+v", got)
		}
	}
	if got[0].RecordedAt.Location() != time.UTC {
		t.Fatalf("recorded_at not UTC: %v", got[0].RecordedAt)
	}
	for _, limit := range []int{0, -1} {
		if _, err := s.ProvenanceOf(ctx, hash, "go", 1, limit); err == nil {
			t.Fatalf("limit %d accepted", limit)
		}
	}
	if got, err := s.ProvenanceOf(ctx, hash, "go", 2, 20); err != nil || len(got) != 0 {
		t.Fatalf("other version: %+v %v", got, err)
	}
}
