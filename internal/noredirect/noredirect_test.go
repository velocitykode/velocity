package noredirect

import "testing"

func TestMark(t *testing.T) {
	if On(t.Context()) || !On(With(t.Context())) {
		t.Fatal("mark")
	}
}
