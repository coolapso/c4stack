package email

import "testing"

func TestCheckUnsubscribe(t *testing.T) {
	for _, ok := range []string{
		"https://acme.example/unsubscribe?t=abc.def",
		"http://localhost:8091/unsubscribe?t=abc",
		"http://127.0.0.1:8091/unsubscribe",
	} {
		if err := CheckUnsubscribe(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "/unsubscribe", "mailto:news@acme.example", "http://acme.example/unsubscribe",
		"https://user@acme.example/u", "https://acme.example/u#x", "https://acme.example/u>, <https://evil.example",
		"https://acme.example/u\r\nBcc: x@example.com", "https://acme.example/" + string(make([]byte, 900)),
	} {
		if err := CheckUnsubscribe(bad); err == nil {
			t.Errorf("%q passed", bad)
		}
	}
}

func TestCheckInline(t *testing.T) {
	good := Inline{ContentID: "chart.1@acme.example", Name: "chart.png", ContentType: "image/png", Data: []byte("x")}
	if err := CheckInline(nil, ""); err != nil {
		t.Error(err)
	}
	if err := CheckInline([]Inline{good}, "<p></p>"); err != nil {
		t.Error(err)
	}
	if err := CheckInline([]Inline{good}, ""); err == nil {
		t.Error("passed without HTML")
	}
	if err := CheckInline([]Inline{good, good}, "<p></p>"); err == nil {
		t.Error("passed a repeated content ID")
	}
	for _, change := range []func(*Inline){
		func(i *Inline) { i.ContentID = "<chart@acme.example>" },
		func(i *Inline) { i.ContentID = "" },
		func(i *Inline) { i.Name = "a\r\nb.png" },
		func(i *Inline) { i.Name = "../a.png" },
		func(i *Inline) { i.ContentType = "text/html" },
		func(i *Inline) { i.ContentType = "image/png\r\nX: y" },
		func(i *Inline) { i.Data = nil },
	} {
		img := good
		change(&img)
		if err := CheckInline([]Inline{img}, "<p></p>"); err == nil {
			t.Errorf("%+v passed", img)
		}
	}
}
