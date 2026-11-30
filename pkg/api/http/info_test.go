// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
)

func TestInfoHandler(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "/api/info", nil)
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	srv := NewMockServer()
	handler := http.HandlerFunc(srv.infoHandler)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v",
			status, http.StatusOK)
	}

	expected := ".*color.*blue.*"
	r := regexp.MustCompile(expected)
	if !r.MatchString(rr.Body.String()) {
		t.Fatalf("handler returned unexpected body:\ngot \n%v \nwant \n%s",
			rr.Body.String(), expected)
	}
}

func TestNodeName(t *testing.T) {
	for _, node := range []string{"", "node-1"} {
		srv := NewMockServer()
		srv.config.NodeName = node
		for name, handler := range map[string]http.HandlerFunc{"info": srv.infoHandler, "pod": srv.podHandler} {
			t.Run(fmt.Sprintf("%s %q", name, node), func(t *testing.T) {
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/"+name, nil))

				var body map[string]any
				if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				got, ok := body["node"]
				if ok != (node != "") || (ok && got != node) {
					t.Errorf("got node %v, present %v, want %q, left out when empty", got, ok, node)
				}
			})
		}
	}
}
