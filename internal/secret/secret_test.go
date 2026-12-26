package secret

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestNeverPrinted(t *testing.T) {
	v := New("hunter2")
	in := struct{ V Value }{v}
	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "v", v, "w", in)
	slog.New(slog.NewTextHandler(&log, nil)).Info("x", "v", v, "w", in)
	j, _ := json.Marshal(in)
	out := log.String() + string(j) + fmt.Sprintf("%v %+v %#v %s %q %x %d", v, v, v, v, v, v, v) +
		fmt.Sprintf("%v %+v %#v", in, in, in) + fmt.Sprint(&in)
	if strings.Contains(out, "hunter2") || strings.Contains(out, "68756e746572") {
		t.Fatalf("secret leaked: %s", out)
	}
	if v.Reveal() != "hunter2" {
		t.Fatal("Reveal lost the value")
	}
}
