package categories

import "testing"

func TestName(t *testing.T) {
	cases := map[string]string{
		"2040":   "Movies/HD",
		" 5040 ": "TV/HD",
		"9999":   "Category 9999",
		"abc":    "abc",
		"":       "",
	}
	for in, want := range cases {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParent(t *testing.T) {
	cases := map[int]int{
		2000: 0,
		2040: 2000,
		5045: 5000,
		9999: 9000,
		0:    0,
	}
	for in, want := range cases {
		if got := Parent(in); got != want {
			t.Errorf("Parent(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestGetAndGroups(t *testing.T) {
	cat, ok := Get(3040)
	if !ok || cat.Name != "Audio/Lossless" {
		t.Errorf("Get(3040) = %+v, %v", cat, ok)
	}
	if _, ok := Get(1234); ok {
		t.Error("Get(1234) unexpectedly found")
	}
	groups := Groups()
	if len(groups) != 8 {
		t.Fatalf("Groups() = %d groups, want 8", len(groups))
	}
	total := 0
	for _, g := range groups {
		if Parent(g.Top.ID) != 0 {
			t.Errorf("group top %d is not top-level", g.Top.ID)
		}
		for _, child := range g.Children {
			if Parent(child.ID) != g.Top.ID {
				t.Errorf("child %d under top %d has parent %d", child.ID, g.Top.ID, Parent(child.ID))
			}
			total++
		}
	}
	if total+len(groups) != len(All) {
		t.Errorf("groups cover %d categories, All has %d", total+len(groups), len(All))
	}
}
