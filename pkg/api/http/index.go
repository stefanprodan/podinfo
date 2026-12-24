// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"bytes"
	"errors"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/stefanprodan/podinfo/v7/pkg/version"
	"github.com/stefanprodan/podinfo/v7/ui"
)

// browserUserAgent matches the User-Agent of the clients that / serves the web
// UI to; other clients get the runtime information.
const browserUserAgent = "^Mozilla.*"

var browserRegexp = regexp.MustCompile(browserUserAgent)

// servesUI reports whether / answers the request with the web UI page. Like
// the route, it matches any of the User-Agent values.
func servesUI(r *http.Request) bool {
	return r.Method == http.MethodGet && slices.ContainsFunc(r.Header.Values("User-Agent"), browserRegexp.MatchString)
}

type uiPage struct {
	tmpl   *template.Template
	csp    string
	assets fs.FS
}

func newUIPage(config *Config) (*uiPage, error) {
	assets, err := fs.Sub(ui.FS, "assets")
	if err != nil {
		return nil, err
	}

	if config.UIPath != "" {
		// vue.html is the page name of the 6.x UI.
		name := filepath.Join(config.UIPath, "index.html")
		if _, err := os.Stat(name); errors.Is(err, fs.ErrNotExist) {
			name = filepath.Join(config.UIPath, "vue.html")
		}
		tmpl, err := template.ParseFiles(name)
		if err != nil {
			return nil, err
		}
		return &uiPage{tmpl: tmpl, assets: assets}, nil
	}

	tmpl, err := template.ParseFS(ui.FS, "index.html")
	if err != nil {
		return nil, err
	}
	return &uiPage{tmpl: tmpl, csp: contentSecurityPolicy(config.UILogo), assets: assets}, nil
}

func contentSecurityPolicy(logo string) string {
	img := "'self'"
	if u, err := url.Parse(logo); err == nil && u.Host != "" {
		if u.Scheme != "" {
			img += " " + u.Scheme + "://" + u.Host
		} else {
			img += " " + u.Host
		}
	}
	return "default-src 'none'; script-src 'self'; style-src 'self'; img-src " + img +
		"; connect-src 'self'; base-uri 'none'; form-action 'none'"
}

// Index godoc
// @Summary Index
// @Description renders podinfo UI when the User-Agent starts with Mozilla, other clients get the runtime information of /api/info as JSON
// @Tags HTTP API
// @Produce html,json
// @Router / [get]
// @Success 200 {string} string "HTML page"
// @Failure 500 {string} string "rendering the page failed"
func (s *Server) indexHandler(w http.ResponseWriter, _ *http.Request) {
	// The page shows what /api/info returns before its first answer: the
	// revision cut to seven characters as podinfo.js does.
	revision := version.REVISION
	if revision == "" {
		revision = "unknown"
	}
	data := struct {
		Title    string
		Logo     string
		Prefix   string
		Message  string
		Version  string
		Revision string
	}{
		Title:    s.config.Hostname,
		Logo:     s.config.UILogo,
		Prefix:   strings.TrimSuffix(s.config.Prefix, "/"),
		Message:  s.config.UIMessage,
		Version:  version.VERSION,
		Revision: revision[:min(7, len(revision))],
	}

	if s.ui.csp != "" {
		w.Header().Set("Content-Security-Policy", s.ui.csp)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var page bytes.Buffer
	if err := s.ui.tmpl.Execute(&page, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(page.Bytes())
}
