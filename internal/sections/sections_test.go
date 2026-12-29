package sections

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

func names(p Pending) []string { return slices.Sorted(maps.Keys(p.Values)) }

func constant(v *string) func(context.Context) any { return func(context.Context) any { return *v } }

func TestOnlyChangesAndDueSections(t *testing.T) {
	ctx := context.Background()
	facts, nodes := "1.37", "n1"
	s := New([]Section{
		{Name: "facts", Every: time.Hour, Collect: constant(&facts)},
		{Name: "nodes", Every: 5 * time.Minute, Collect: constant(&nodes)},
	})
	if p := s.Due(ctx, t0); !slices.Equal(names(p), []string{"facts", "nodes"}) {
		t.Fatalf("démarrage : %v", names(p))
	}
	// L'envoi a échoué : pas d'Accept, tout repart.
	p := s.Due(ctx, t0.Add(time.Minute))
	if len(p.Values) != 2 {
		t.Fatalf("nouvel essai : %v", names(p))
	}
	s.Accept(p, t0)
	if p := s.Due(ctx, t0.Add(2*time.Minute)); p.Values != nil {
		t.Fatalf("rien n'a changé : %v", names(p))
	}
	facts = "1.38"
	p = s.Due(ctx, t0.Add(3*time.Minute))
	if !slices.Equal(names(p), []string{"facts"}) {
		t.Fatalf("changement : %v", names(p))
	}
	s.Accept(p, t0.Add(3*time.Minute))
	if p := s.Due(ctx, t0.Add(5*time.Minute)); !slices.Equal(names(p), []string{"nodes"}) {
		t.Fatalf("à l'échéance : %v", names(p))
	}
}

func TestFingerprintKeepsNoiseQuiet(t *testing.T) {
	type value struct{ Failed, Runs int }
	ctx, v := context.Background(), value{Failed: 0, Runs: 10}
	s := New([]Section{{
		Name: "workloads", Every: time.Hour,
		Collect:     func(context.Context) any { return v },
		Fingerprint: func(v any) any { return v.(value).Failed },
	}})
	s.Accept(s.Due(ctx, t0), t0)
	v.Runs = 11
	if p := s.Due(ctx, t0.Add(time.Minute)); len(p.Values) != 0 {
		t.Fatal("un passage de plus ne fait pas repartir la section")
	}
	if p := s.Due(ctx, t0.Add(time.Hour)); p.Values["workloads"] != v {
		t.Fatalf("à l'échéance, la valeur du moment part entière : %v", p.Values)
	}
	v.Failed = 1
	if p := s.Due(ctx, t0.Add(2*time.Minute)); p.Values["workloads"] != v {
		t.Fatalf("un échec part tout de suite : %v", p.Values)
	}
}

func TestSkippedSectionLeavesTheOthersAlone(t *testing.T) {
	ctx, readable := context.Background(), true
	s := New([]Section{
		{Name: "agent", Every: time.Minute, Collect: func(context.Context) any { return "ok" }},
		{Name: "nodes", Every: time.Hour, Collect: func(context.Context) any {
			if !readable {
				return Skip
			}
			return "n1"
		}},
	})
	s.Accept(s.Due(ctx, t0), t0)

	// Rien n'a pu être lu : la section ne part pas, même quand son délai est passé.
	readable = false
	if p := s.Due(ctx, t0.Add(2*time.Hour)); !slices.Equal(names(p), []string{"agent"}) {
		t.Fatalf("section illisible : %v", names(p))
	}
	if all := s.CollectAll(ctx); len(all) != 1 || all["agent"] != "ok" {
		t.Errorf("collect : %v", all)
	}
	// Relue sans changement avant son délai : rien à renvoyer.
	readable = true
	if p := s.Due(ctx, t0.Add(30*time.Second)); len(p.Values) != 0 {
		t.Errorf("rien n'a changé : %v", names(p))
	}
}
