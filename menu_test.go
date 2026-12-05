package main

import "testing"

func TestMenuLabel(t *testing.T) {
	cases := []struct{ goos, text, want string }{
		{"windows", "Batman & Robin_01.cbz", "Batman && Robin_01.cbz"},
		{"linux", "Batman & Robin_01.cbz", "Batman & Robin__01.cbz"},
		{"darwin", "Batman & Robin_01.cbz", "Batman & Robin_01.cbz"},
	}
	for _, c := range cases {
		if got := menuLabelFor(c.goos, c.text); got != c.want {
			t.Errorf("%s: menuLabelFor(%q) = %q, want %q", c.goos, c.text, got, c.want)
		}
	}
}
