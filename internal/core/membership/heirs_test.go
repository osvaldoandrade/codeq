package membership

import (
	"slices"
	"testing"
)

func TestHeirs(t *testing.T) {
	t.Parallel()
	led := func(leader string, g Group) Group { g.Leader = leader; return g }
	behind := func(id string, g Group) Group {
		for i := range g.Servers {
			if g.Servers[i].ID != id {
				g.Servers[i].LastLog = g.LastIndex
			}
		}
		return g
	}
	for _, tc := range []struct {
		name   string
		groups []Group
		want   []string
		led    []int
	}{
		{"equals, by their IDs", []Group{group(up, up, up)}, []string{"n2", "n3"}, []int{0}},
		{"the leader of the first group", []Group{led("n3", group(up, up, up)), group(up, up, up)}, []string{"n3", "n2"}, []int{1}},
		{
			"the leader of the first group, although it is behind",
			[]Group{led("n3", group(up, up, up)), behind("n3", group(up, up, up))},
			[]string{"n3", "n2"},
			[]int{1},
		},
		{"the one that could take the most", []Group{group(up, silent, up), group(up, up, up)}, []string{"n3", "n2"}, []int{0, 1}},
		{"the one that is closest", []Group{behind("n2", group(up, up, up))}, []string{"n3", "n2"}, []int{0}},
		{"no member without a vote", []Group{group(up, learning, up)}, []string{"n3"}, []int{0}},
		{"nobody who does not answer", []Group{group(up, silent, silent)}, []string{}, []int{0}},
		{"nobody else", []Group{group(up)}, []string{}, []int{0}},
		{"nothing to take", []Group{led("n2", group(up, up, up))}, []string{}, nil},
	} {
		for i := range tc.groups {
			tc.groups[i].Number = i
		}
		n := Node{ID: "n1", Groups: tc.groups}
		if got := n.Heirs(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if got := n.Led(); !slices.Equal(got, tc.led) {
			t.Errorf("%s: it leads %v, want %v", tc.name, got, tc.led)
		}
	}
}
