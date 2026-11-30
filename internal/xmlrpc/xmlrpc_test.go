package xmlrpc

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecodeCCUAnswer(t *testing.T) {
	// Shape of an HMIPServer answer: untyped strings, i4, double, array, struct, ISO-8859-1
	body := "<?xml version='1.0' encoding='ISO-8859-1'?><methodResponse><params><param><value><array><data>" +
		"<value><struct><member><name>TYPE</name><value>HmIP-SWDO</value></member>" +
		"<member><name>ADDRESS</name><value>0000000000AB01</value></member>" +
		"<member><name>VERSION</name><value><i4>12</i4></value></member>" +
		"<member><name>V</name><value><double>2.9</double></value></member>" +
		"<member><name>NAME</name><value><string>K\xfcche</string></value></member>" +
		"<member><name>CHILDREN</name><value><array><data><value>0000000000AB01:0</value></data></array></value></member>" +
		"</struct></value></data></array></value></param></params></methodResponse>"
	v, err := Decode(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	m := v.([]any)[0].(map[string]any)
	if m["TYPE"] != "HmIP-SWDO" || m["VERSION"] != 12 || m["V"] != 2.9 || m["NAME"] != "Küche" {
		t.Fatalf("decoded %#v", m)
	}
	if m["CHILDREN"].([]any)[0] != "0000000000AB01:0" {
		t.Fatalf("children %#v", m["CHILDREN"])
	}
}

func TestFault(t *testing.T) {
	body := `<?xml version="1.0"?><methodResponse><fault><value><struct><member><name>faultCode</name><value><i4>-2</i4></value></member><member><name>faultString</name><value>Unknown instance</value></member></struct></value></fault></methodResponse>`
	_, err := Decode(strings.NewReader(body))
	f, ok := err.(*Fault)
	if !ok || f.Code != -2 || f.String != "Unknown instance" {
		t.Fatalf("got %v", err)
	}
}

func TestCallEncodesParams(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><boolean>1</boolean></value></param></params></methodResponse>`))
	}))
	defer srv.Close()
	v, err := New(srv.URL).Call(context.Background(), "getParamset", "A<B:0", "VALUES", []any{1, true})
	if err != nil || v != true {
		t.Fatalf("v=%v err=%v", v, err)
	}
	if !strings.Contains(got, "<methodName>getParamset</methodName>") || !strings.Contains(got, "<value>A&lt;B:0</value>") ||
		!strings.Contains(got, "<array><data><value><i4>1</i4></value><value><boolean>1</boolean></value></data></array>") {
		t.Fatalf("request %s", got)
	}
}
