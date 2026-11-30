package ccu

import (
	"context"
	"strings"
	"testing"
)

func TestOnlyReadMethodsCanBeSent(t *testing.T) {
	c := New("127.0.0.1")
	for _, m := range []string{"setValue", "putParamset", "init", "reportValueUsage", "ReGa.runScript", "Program.execute", "Interface.setValue"} {
		if _, err := c.call(context.Background(), "HmIP-RF", m); err == nil || !strings.Contains(err.Error(), "not a read method") {
			t.Fatalf("%s: %v", m, err)
		}
		if err := c.jsonrpc(context.Background(), m, nil, nil); err == nil {
			t.Fatalf("json-rpc %s allowed", m)
		}
	}
}

func TestNamesNeedAConfiguredUser(t *testing.T) {
	if _, err := New("127.0.0.1").Names(context.Background(), "", ""); err != ErrNoUser {
		t.Fatal(err)
	}
}

func TestRoomNames(t *testing.T) {
	if RoomName("${roomKitchen}") != "Küche" || RoomName("${roomUnknown}") != "" || RoomName(" Bad oben ") != "Bad oben" {
		t.Fatal("room names")
	}
}
