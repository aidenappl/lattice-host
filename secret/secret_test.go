package secret

import "testing"

func TestSaveLoad(t *testing.T) {
	dir := t.TempDir()
	if err := Save(dir, "lht_abc\n"); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil || got != "lht_abc" {
		t.Fatalf("Load = %q, %v", got, err)
	}
}
