package backendtest

import (
	"context"
	"errors"
	"testing"

	"github.com/mistakenot/auto-shared/backend"
)

func TestFakeFindAndList(t *testing.T) {
	ctx := context.Background()
	f := &Fake{NameVal: "fake"}
	for _, spec := range []backend.StartSpec{
		{Name: "run-b", Owner: "proj-a"},
		{Name: "run-a", Owner: "proj-a"},
		{Name: "run-c", Owner: "proj-b"},
	} {
		if _, err := f.Start(ctx, &spec); err != nil {
			t.Fatalf("Start %s: %v", spec.Name, err)
		}
	}

	b, ok, err := f.Find(ctx, "run-a")
	if err != nil || !ok || b != (backend.Binding{Manager: "fake", Target: "run-a"}) {
		t.Fatalf("Find(run-a) = %+v, %v, %v", b, ok, err)
	}
	if _, ok, err := f.Find(ctx, "run-z"); err != nil || ok {
		t.Fatalf("Find(run-z) = found %v, err %v; want not found", ok, err)
	}

	got, err := f.List(ctx, "proj-a")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 || got[0].Target != "run-a" || got[1].Target != "run-b" {
		t.Fatalf("List(proj-a) = %+v, want run-a, run-b", got)
	}
	if got, _ := f.List(ctx, ""); len(got) != 0 {
		t.Fatalf("List(\"\") = %+v, want nothing", got)
	}

	if err := f.Stop(ctx, b); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, ok, _ := f.Find(ctx, "run-a"); ok {
		t.Fatal("Find after Stop still finds the run")
	}
	if got, _ := f.List(ctx, "proj-a"); len(got) != 1 || got[0].Target != "run-b" {
		t.Fatalf("List after Stop = %+v, want run-b only", got)
	}

	f.SetLost()
	if _, ok, _ := f.Find(ctx, "run-b"); ok {
		t.Fatal("a lost fake should hold nothing")
	}

	boom := errors.New("boom")
	f.SetFindErr(boom)
	f.SetListErr(boom)
	if _, _, err := f.Find(ctx, "run-b"); !errors.Is(err, boom) {
		t.Fatalf("Find err = %v, want boom", err)
	}
	if _, err := f.List(ctx, "proj-a"); !errors.Is(err, boom) {
		t.Fatalf("List err = %v, want boom", err)
	}
}

func TestFakeAnnotate(t *testing.T) {
	ctx := context.Background()
	f := &Fake{}
	var b backend.Backend = f
	a, ok := b.(backend.Annotator)
	if !ok {
		t.Fatal("Fake should implement backend.Annotator")
	}
	binding := backend.Binding{Manager: "tmux", Target: "run-a"}
	if err := a.Annotate(ctx, binding, backend.DisplayWorking, "started"); err != nil {
		t.Fatalf("Annotate: %v", err)
	}
	boom := errors.New("boom")
	f.SetAnnotateErr(boom)
	if err := a.Annotate(ctx, binding, backend.DisplayFailed, "exit 1"); !errors.Is(err, boom) {
		t.Fatalf("Annotate err = %v, want boom", err)
	}
	got := f.Annotations()
	want := []Annotation{
		{Binding: binding, State: backend.DisplayWorking, Message: "started"},
		{Binding: binding, State: backend.DisplayFailed, Message: "exit 1"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("Annotations = %+v, want %+v", got, want)
	}
}
