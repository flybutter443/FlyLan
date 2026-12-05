package proto

import "testing"

func TestResolve(t *testing.T) {
	all := Quality{Low: &ProfileSpec{Width: 1280, FPS: 20, Kbps: 3000}}
	pc := Quality{Low: &ProfileSpec{FPS: 10}, WANHigh: &ProfileSpec{Kbps: 1500}}
	r := Resolve(all, pc)
	if *r.Low != (ProfileSpec{Width: 1280, FPS: 10, Kbps: 3000}) {
		t.Fatalf("low %+v", *r.Low)
	}
	if *r.WANHigh != (ProfileSpec{Width: 1920, FPS: 30, Kbps: 1500}) {
		t.Fatalf("wan-high %+v", *r.WANHigh)
	}
	if r.High != nil || r.WANLow != nil {
		t.Fatalf("unset entries must stay nil: %+v", r)
	}
	if r := Resolve(Quality{}, Quality{}); r.Low != nil {
		t.Fatal("empty resolved to something")
	}
}

func TestValidAndClean(t *testing.T) {
	q := Quality{Low: &ProfileSpec{FPS: 10}, High: &ProfileSpec{}}
	if !q.Valid() || !q.Clean() || q.High != nil || q.Low == nil {
		t.Fatalf("partial %+v", q)
	}
	for _, bad := range []ProfileSpec{{FPS: 4}, {Width: 1281}, {Width: 100}, {Kbps: 60000}} {
		b := bad
		if (&Quality{Low: &b}).Valid() {
			t.Fatalf("%+v accepted", bad)
		}
	}
	if (&Quality{}).Clean() {
		t.Fatal("empty quality has entries")
	}
}
