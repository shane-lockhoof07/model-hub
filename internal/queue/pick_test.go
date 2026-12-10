package queue

import (
	"testing"
	"time"
)

var denver, _ = time.LoadLocation("America/Denver")

func models() Models {
	f, b := ParseModels("qwen3.5:4b,qwen3.5:9b,nomic-embed-text", "gemma4:26b,qwen3.5:35b")
	w, _ := ParseWindow("23:00-06:00")
	return Models{Fast: f, Big: b, Window: w, Loc: denver}
}

func at(h, m int) time.Time { return time.Date(2026, 12, 10, h, m, 0, 0, denver) }

func item(id int64, model, prio string, created time.Time) Item {
	return Item{ID: id, Model: model, Priority: prio, CreatedAt: created}
}

func TestWindowAndModels(t *testing.T) {
	m := models()
	if !m.Known("nomic-embed-text:latest") || m.Known("llama3") {
		t.Fatal("known models")
	}
	for _, c := range []struct {
		h    int
		open bool
	}{{22, false}, {23, true}, {2, true}, {5, true}, {6, false}, {14, false}} {
		if got := m.Allowed("gemma4:26b", at(c.h, 30)); got != c.open {
			t.Errorf("%02d:30 big allowed=%v", c.h, got)
		}
	}
	if !m.Allowed("qwen3.5:4b", at(14, 0)) {
		t.Error("fast models are always allowed")
	}
	if _, err := ParseWindow("23-6"); err == nil {
		t.Error("bad window accepted")
	}
}

func TestPriorityOrder(t *testing.T) {
	now := at(14, 0)
	items := []Item{
		item(1, "qwen3.5:9b", "bulk", now.Add(-time.Hour)),
		item(2, "qwen3.5:4b", "interactive", now),
		item(3, "qwen3.5:9b", "deadline", now.Add(-time.Minute)),
	}
	if p, _ := Pick(items, Run{}, models(), now); p.ID != 2 {
		t.Fatalf("interactive first, got %d", p.ID)
	}
	if p, _ := Pick(items[:1:1], Run{}, models(), now); p.ID != 1 {
		t.Fatal("bulk when alone")
	}
}

func TestStaysOnLoadedModel(t *testing.T) {
	now := at(14, 0)
	cur := Run{Model: "qwen3.5:9b", Started: now.Add(-time.Minute), Count: 3}
	items := []Item{
		item(1, "qwen3.5:4b", "interactive", now.Add(-30*time.Second)), // fresh: waits
		item(2, "qwen3.5:9b", "bulk", now.Add(-time.Hour)),
	}
	if p, _ := Pick(items, cur, models(), now); p.ID != 2 {
		t.Fatalf("should drain the loaded model, got %d", p.ID)
	}
	// After two minutes the interactive request interrupts the run.
	if p, _ := Pick(items, cur, models(), now.Add(2*time.Minute)); p.ID != 1 {
		t.Fatalf("overdue interactive should switch, got %d", p.ID)
	}
	// A bulk request for another model never interrupts.
	items[0].Priority = "bulk"
	if p, _ := Pick(items, cur, models(), now.Add(time.Hour)); p.ID != 2 {
		t.Fatal("bulk must not interrupt")
	}
	// Run limits end the run: the most urgent overall goes next.
	cur.Count = RunMaxCount
	items[0].Priority = "deadline"
	if p, _ := Pick(items, cur, models(), now); p.ID != 1 {
		t.Fatalf("run cap: got %d", p.ID)
	}
}

func TestDeadlineSoonCountsAsInteractive(t *testing.T) {
	now := at(5, 40)
	dl := at(6, 0)
	cur := Run{Model: "qwen3.5:35b", Started: now.Add(-5 * time.Minute)}
	items := []Item{
		{ID: 1, Model: "qwen3.5:9b", Priority: "deadline", Deadline: &dl, CreatedAt: now.Add(-3 * time.Hour)},
		item(2, "qwen3.5:35b", "bulk", now.Add(-time.Hour)),
	}
	if p, _ := Pick(items, cur, models(), now); p.ID != 1 {
		t.Fatalf("near deadline should switch, got %d", p.ID)
	}
	far := at(9, 0)
	items[0].Deadline = &far
	if p, _ := Pick(items, cur, models(), now); p.ID != 2 {
		t.Fatalf("far deadline waits for the run, got %d", p.ID)
	}
}

func TestBigModelsWaitForWindowAndNotBefore(t *testing.T) {
	day := at(14, 0)
	items := []Item{item(1, "qwen3.5:35b", "interactive", day)}
	if _, ok := Pick(items, Run{}, models(), day); ok {
		t.Fatal("big model ran in the day")
	}
	if _, ok := Pick(items, Run{}, models(), at(23, 5)); !ok {
		t.Fatal("big model should run at night")
	}
	later := day.Add(time.Hour)
	items = []Item{{ID: 2, Model: "qwen3.5:4b", Priority: "bulk", NotBefore: &later, CreatedAt: day}}
	if _, ok := Pick(items, Run{}, models(), day); ok {
		t.Fatal("ran before not_before")
	}
}
