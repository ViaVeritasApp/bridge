package platform

import (
	"slices"
	"strconv"
	"testing"
)

func TestGroupsForCapsOnDarwin(t *testing.T) {
	// The account of the macOS report: staff (20) primary, in 17 groups with
	// admin (80) among them.
	ids := []string{"20", "12", "61", "79", "80", "81", "98", "101", "701", "33", "100", "204", "250", "395", "398", "399", "400"}
	got := groupsFor("darwin", 20, ids)
	if len(got) != 16 {
		t.Fatalf("darwin: %d groups, want 16: %v", len(got), got)
	}
	if got[0] != 20 {
		t.Fatalf("darwin: the primary group isn't first: %v", got)
	}
	if !slices.Contains(got, 80) {
		t.Fatalf("darwin: admin was cut: %v", got)
	}
	want := []uint32{20, 12, 61, 79, 80, 81, 98, 101, 701, 33, 100, 204, 250, 395, 398, 399}
	if !slices.Equal(got, want) {
		t.Fatalf("darwin: %v, want %v", got, want)
	}
}

func TestGroupsForPrimaryFirstAndDeduplicated(t *testing.T) {
	got := groupsFor("darwin", 20, []string{"80", "20", "12", "80", "x", "12"})
	if want := []uint32{20, 80, 12}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

func TestGroupsForNoCapOnLinux(t *testing.T) {
	var ids []string
	for i := 1; i <= 40; i++ {
		ids = append(ids, strconv.Itoa(1000+i))
	}
	got := groupsFor("linux", 1000, ids)
	if len(got) != 41 || got[0] != 1000 {
		t.Fatalf("linux: %d groups starting %d, want 41 starting 1000", len(got), got[0])
	}
}
