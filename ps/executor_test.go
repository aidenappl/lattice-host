package ps

import (
	"context"
	"strings"
	"testing"
)

func TestListAcceptsObjectArrayAndNothing(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{`{"l":{"a":1}}`, 1},
		{`{"l":[{"a":1},{"a":2}]}`, 2},
		{`{"l":null}`, 0},
		{`{}`, 0},
	} {
		var v struct {
			L List[struct{ A int }] `json:"l"`
		}
		if err := Decode("t", []byte(tc.in), &v); err != nil || len(v.L) != tc.want {
			t.Errorf("%s: len %d err %v", tc.in, len(v.L), err)
		}
	}
}

func TestDecodeStripsBOMAndAllowsEmpty(t *testing.T) {
	var v map[string]int
	if err := Decode("t", []byte("\xef\xbb\xbf{\"a\":1}\r\n"), &v); err != nil || v["a"] != 1 {
		t.Fatalf("BOM: %v %v", v, err)
	}
	if err := Decode("t", []byte("  \r\n"), &v); err != nil {
		t.Fatalf("empty: %v", err)
	}
}

func TestFake(t *testing.T) {
	f := &Fake{Outputs: map[string]string{"x": `[1,2]`}}
	var got List[int]
	if err := f.JSON(context.Background(), "x", "", &got); err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
	if err := f.JSON(context.Background(), "missing", "", &got); err == nil {
		t.Fatal("want error for a script with no fixture")
	}
	if len(f.Calls) != 2 {
		t.Fatal(f.Calls)
	}
}

func TestWithParamsRoundTrip(t *testing.T) {
	in := map[string]any{"name": "x'; Remove-Item C:\\ -Recurse #", "n": 3.0}
	s := WithParams("Get-VM", in)
	if strings.Contains(s, "Remove-Item") {
		t.Fatal("a parameter value reached the script source")
	}
	var out map[string]any
	if err := ParamsOf(s, &out); err != nil || out["name"] != in["name"] || out["n"] != 3.0 {
		t.Fatalf("%v %v", out, err)
	}
}
