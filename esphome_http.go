package main

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

// --- ESPHome Direct HTTP (the web_server component's REST API) ---
//
// A plug that runs ESPHome with `web_server:` in its YAML answers
//   GET  /switch/<name>           {"id":"switch/<name>","state":"ON","value":true}
//   POST /switch/<name>/turn_on   200 OK
//   POST /switch/<name>/turn_off  200 OK
//   GET  /sensor/<name>           {"id":"sensor/<name>","state":"95.3 W","value":95.3}
// where <name> is the entity's name as written in the YAML, or
// <device>/<name> for an entity of a sub-device. Firmware before 2026.1 named
// entities in the URL by their object ID instead (lower case, spaces as
// underscores), 2026.1 to 2026.6 take both, and later ones the name only. So a
// 404 on the name is asked again by object ID.

// espHomeConfirmWithin is how long a switch may take to report the state it
// was asked for. A GPIO relay answers at once; a template switch may not.
const espHomeConfirmWithin = 2500 * time.Millisecond

// normalizeESPHomeEntity takes the name of an entity as a person may type it:
// the name in the YAML, or the id the event stream shows ("switch/Relay"). It
// answers the bare name. The older id, "switch-relay", is left as it is, since
// a switch may have that very name; espHomeNames tries both.
func normalizeESPHomeEntity(raw, domain string) string {
	s := strings.TrimSpace(raw)
	if p := domain + "/"; len(s) > len(p) && strings.EqualFold(s[:len(p)], p) {
		s = strings.TrimSpace(s[len(p):])
	}
	if strings.ContainsAny(s, "\r\n\t") {
		return ""
	}
	return s
}

// espHomeObjectID is the object ID ESPHome derives from an entity's name:
// lower case, and anything other than a letter, digit, '-' or '_' as '_'.
func espHomeObjectID(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// espHomeNames is what an entity may be called in a URL, the likeliest first:
// its name, its object ID, and what follows the domain in an older id.
func espHomeNames(domain, name string) []string {
	names := []string{name}
	if id := espHomeObjectID(name); id != name {
		names = append(names, id)
	}
	if id, found := strings.CutPrefix(name, domain+"-"); found && id != "" && id == espHomeObjectID(id) {
		names = append(names, id)
	}
	return names
}

// espHomeSwitchKey is one key for all the names that may reach one switch, so
// that two printers cannot take it under two of them. Letters outside ASCII
// stay, though an object ID has none: they are all that tells some names apart.
func espHomeSwitchKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r == '/' || r > unicode.MaxASCII {
			b.WriteRune(r)
		} else {
			b.WriteString(espHomeObjectID(string(r)))
		}
	}
	key := b.String()
	if id, found := strings.CutPrefix(key, "switch-"); found && id != "" {
		return id
	}
	return key
}

// espHomeFriendlyName names a plug by its address and its switch, so that two
// switches of one device can be told apart.
func (c DeviceConfig) espHomeFriendlyName() string {
	return c.HTTPHost + " " + c.espHomeSwitch()
}

// errESPHomeUser is the answer for a user name a digest login cannot carry: the
// header holds it in quotes, and ESP8266 splits the header at commas.
var errESPHomeUser = errors.New(`The ESPHome user name cannot hold " or ,`)

func validESPHomeUser(user string) bool {
	return !strings.ContainsAny(user, `",`)
}

func (c DeviceConfig) espHomeSwitch() string {
	return normalizeESPHomeEntity(c.ESPHomeSwitch, "switch")
}

func (c DeviceConfig) espHomePowerSensor() string {
	return normalizeESPHomeEntity(c.ESPHomePowerSensor, "sensor")
}

// espHomeLogin is the login a plug's web server asked for.
type espHomeLogin struct {
	digest               bool
	realm, nonce, opaque string
	count                atomic.Uint32 // requests answered with this nonce
}

var authParam = regexp.MustCompile(`([a-zA-Z]+)\s*=\s*(?:"([^"]*)"|([^\s,]+))`)

// espHomeLoginOf reads the login a 401 asks for, or nil when it is none this
// extension can answer. ESPHome's digest is MD5 with qop=auth. A 401 that asks
// for no login gets none: ESPHome always names the one it wants.
func espHomeLoginOf(h http.Header) *espHomeLogin {
	basic := false
	for _, challenge := range h.Values("WWW-Authenticate") {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(challenge), " ")
		if strings.EqualFold(scheme, "Basic") {
			basic = true
		}
		if !strings.EqualFold(scheme, "Digest") {
			continue
		}
		params := map[string]string{}
		for _, kv := range authParam.FindAllStringSubmatch(rest, -1) {
			params[strings.ToLower(kv[1])] = kv[2] + kv[3]
		}
		qop := strings.FieldsFunc(params["qop"], func(r rune) bool { return r == ',' || r == ' ' })
		if alg := params["algorithm"]; (alg == "" || strings.EqualFold(alg, "MD5")) && params["nonce"] != "" && slices.Contains(qop, "auth") {
			return &espHomeLogin{digest: true, realm: params["realm"], nonce: params["nonce"], opaque: params["opaque"]}
		}
	}
	if basic {
		return &espHomeLogin{}
	}
	return nil
}

// sign puts the user name and password on a request, as the plug asked.
func (l *espHomeLogin) sign(req *http.Request, user, password string) error {
	if !l.digest {
		req.SetBasicAuth(user, password)
		return nil
	}
	if !validESPHomeUser(user) {
		return errESPHomeUser
	}
	md5Hex := func(s string) string {
		sum := md5.Sum([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	uri := req.URL.RequestURI()
	cnonce := rand.Text()
	nc := fmt.Sprintf("%08x", l.count.Add(1))
	response := md5Hex(strings.Join([]string{
		md5Hex(user + ":" + l.realm + ":" + password), l.nonce, nc, cnonce, "auth", md5Hex(req.Method + ":" + uri),
	}, ":"))
	header := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", qop=auth, nc=%s, cnonce="%s", response="%s"`,
		user, l.realm, l.nonce, uri, nc, cnonce, response)
	if l.opaque != "" {
		header += fmt.Sprintf(`, opaque="%s"`, l.opaque)
	}
	req.Header.Set("Authorization", header)
	return nil
}

// espHomeHTTPRequest asks the plug, and answers its login when it has one. The
// login it asked for is kept, so later requests carry it at once. The password
// is sent only to a plug that asks, and in the way it asks for. A plug that once
// asked for a digest is never sent the password itself, whatever it asks later,
// until a person types the password again.
func (m *module) espHomeHTTPRequest(ctx context.Context, cfg DeviceConfig, method, path string) (int, []byte, error) {
	base := cfg.httpBaseURL()
	if base == "" {
		return 0, nil, errors.New("ESPHome host or IP is required")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
	}
	host := strings.ToLower(base)
	var login *espHomeLogin
	if known, ok := m.espHomeLogins.Load(host); ok && cfg.HTTPPassword != "" {
		login = known.(*espHomeLogin)
	}
	status, header, body, err := m.espHomeSend(ctx, cfg, method, base+path, login)
	if err == nil && status == http.StatusUnauthorized && cfg.HTTPPassword != "" {
		// No login was sent yet, or the plug restarted and wants another one.
		asked := espHomeLoginOf(header)
		if asked != nil && (login == nil || asked.digest) {
			if status, _, body, err = m.espHomeSend(ctx, cfg, method, base+path, asked); err == nil && status != http.StatusUnauthorized {
				m.espHomeLogins.Store(host, asked)
			}
		}
	}
	if err != nil {
		return status, nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return status, body, errors.New("ESPHome web server authentication failed (check user name and password)")
	}
	return status, body, nil
}

// forgetESPHomeLogin drops the login a plug asked for. A person who types the
// password again may have changed the plug from a digest login to Basic.
func (m *module) forgetESPHomeLogin(cfg DeviceConfig) {
	m.espHomeLogins.Delete(strings.ToLower(cfg.httpBaseURL()))
}

func (m *module) espHomeSend(ctx context.Context, cfg DeviceConfig, method, address string, login *espHomeLogin) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, nil)
	if err != nil {
		return 0, nil, nil, withoutURL(err)
	}
	if login != nil {
		user := strings.TrimSpace(cfg.HTTPUser)
		if user == "" {
			user = "admin"
		}
		if err := login.sign(req, user, cfg.HTTPPassword); err != nil {
			return 0, nil, nil, err
		}
	}
	resp, err := m.getHTTPClient().Do(req)
	if err != nil {
		// The address holds the name of the switch.
		return 0, nil, nil, withoutURL(err)
	}
	defer resp.Body.Close()
	if isRedirect(resp.StatusCode) {
		return resp.StatusCode, nil, nil, redirectError("ESPHome plug", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, resp.Header, body, withoutURL(err)
}

// espHomeEntityRequest asks for one entity by each name it may have, until one
// is not answered with a 404. The name that answered is kept and asked first,
// so an older plug is asked once per poll and not twice.
func (m *module) espHomeEntityRequest(ctx context.Context, cfg DeviceConfig, method, domain, name, action string) (int, []byte, error) {
	if name == "" {
		return 0, nil, fmt.Errorf("ESPHome %s name is required", domain)
	}
	cacheKey := strings.ToLower(cfg.httpBaseURL()) + "|" + domain + "|" + name
	names := espHomeNames(domain, name)
	if known, ok := m.espHomeNames.Load(cacheKey); ok {
		first := known.(string)
		names = append([]string{first}, slices.DeleteFunc(names, func(n string) bool { return n == first })...)
	}
	var (
		status int
		body   []byte
		err    error
	)
	for _, n := range names {
		// ESPHome reads a plus sign in a path as a space.
		path := "/" + domain + "/" + strings.ReplaceAll(url.PathEscape(n), "+", "%2B") + action
		status, body, err = m.espHomeHTTPRequest(ctx, cfg, method, path)
		if err != nil || status != http.StatusNotFound {
			if err == nil && status >= 200 && status < 300 {
				m.espHomeNames.Store(cacheKey, n)
			}
			return status, body, err
		}
	}
	return status, body, err
}

// espHomeNotFound is the error for a name the plug does not know. It leaves the
// name out, because the text may reach the diagnostics file.
func espHomeNotFound(domain string) error {
	return fmt.Errorf("ESPHome has no %s with this name (HTTP 404)", domain)
}

type espHomeEntityState struct {
	State *string         `json:"state"`
	Value json.RawMessage `json:"value"`
}

// espHomeSwitchState reads ON or OFF from a switch's JSON.
func espHomeSwitchState(raw []byte) (string, bool) {
	var st espHomeEntityState
	if json.Unmarshal(raw, &st) != nil {
		return "", false
	}
	var on *bool // a null leaves it nil
	if len(st.Value) > 0 && json.Unmarshal(st.Value, &on) == nil && on != nil {
		if *on {
			return "ON", true
		}
		return "OFF", true
	}
	if st.State != nil {
		return normalizeGenericBoolState(*st.State)
	}
	return "", false
}

// espHomeWatts reads watts from a sensor's JSON, whose state text names the
// unit. It answers nil for a sensor that has no value now, and an error for
// one that does not measure power.
func espHomeWatts(raw []byte) (*float64, error) {
	var st espHomeEntityState
	if json.Unmarshal(raw, &st) != nil {
		return nil, errors.New("ESPHome answered the power sensor with no reading")
	}
	if _, ok := parseReading(string(st.Value)); !ok {
		return nil, nil
	}
	unit := ""
	if st.State != nil {
		unit = strings.TrimLeft(strings.TrimSpace(*st.State), "+-.0123456789 ")
	}
	w, ok := haPowerWatts(string(st.Value), unit)
	if !ok {
		return nil, errors.New("The ESPHome power sensor does not measure watts")
	}
	return &w, nil
}

func (m *module) markESPHomeOffline(cfg DeviceConfig, err error) {
	m.mu.Lock()
	plug := m.ensureDriverPlugLocked(cfg.plugKey(), DriverESPHomeHTTP, cfg.espHomeFriendlyName())
	offline := false
	plug.Online = &offline
	plug.LastError = err.Error()
	m.mu.Unlock()
}

func (m *module) pollESPHomeHTTPPlug(ctx context.Context, cfg DeviceConfig) error {
	key := cfg.plugKey()
	status, raw, err := m.espHomeEntityRequest(ctx, cfg, http.MethodGet, "switch", cfg.espHomeSwitch(), "")
	if err == nil && (status < 200 || status >= 300) {
		if status == http.StatusNotFound {
			err = espHomeNotFound("switch")
		} else {
			err = fmt.Errorf("ESPHome returned HTTP %d", status)
		}
	}
	state := ""
	if err == nil {
		var ok bool
		if state, ok = espHomeSwitchState(raw); !ok {
			err = errors.New("ESPHome answered the switch with no state")
		}
	}
	if err != nil {
		m.markESPHomeOffline(cfg, err)
		return err
	}

	// The power sensor is optional, and a reading that does not come leaves
	// the switch's state as it is. It leaves no reading either: energy would
	// go on counting from the last one.
	var watts *float64
	sensorErr := ""
	if sensor := cfg.espHomePowerSensor(); sensor != "" {
		sStatus, sRaw, sErr := m.espHomeEntityRequest(ctx, cfg, http.MethodGet, "sensor", sensor, "")
		switch {
		case sErr != nil:
			sensorErr = sErr.Error()
		case sStatus == http.StatusNotFound:
			sensorErr = espHomeNotFound("sensor").Error()
		case sStatus < 200 || sStatus >= 300:
			sensorErr = fmt.Sprintf("ESPHome returned HTTP %d for the power sensor", sStatus)
		default:
			if watts, sErr = espHomeWatts(sRaw); sErr != nil {
				sensorErr = sErr.Error()
			}
		}
	}

	now := time.Now()
	online := true
	m.mu.Lock()
	plug := m.ensureDriverPlugLocked(key, DriverESPHomeHTTP, cfg.espHomeFriendlyName())
	plug.Online = &online
	plug.LastError = sensorErr
	plug.UpdatedAt = &now
	plug.setRelayState(1, state)
	plug.PowerWatts = watts
	if watts != nil {
		plug.meterAt = now
	}
	m.notifyWaitersLocked(key, 1, stateEvent{State: state})
	m.mu.Unlock()
	return nil
}

func (m *module) switchESPHomeHTTPPlugVerified(ctx context.Context, cfg DeviceConfig, wantOn bool) error {
	wantState, action := "OFF", "/turn_off"
	if wantOn {
		wantState, action = "ON", "/turn_on"
	}
	status, _, err := m.espHomeEntityRequest(ctx, cfg, http.MethodPost, "switch", cfg.espHomeSwitch(), action)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return espHomeNotFound("switch")
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("ESPHome returned HTTP %d", status)
	}

	// The plug took the command, so a read that fails is asked again like one
	// that still shows the old state.
	deadline := time.Now().Add(espHomeConfirmWithin)
	for {
		err := m.pollESPHomeHTTPPlug(ctx, cfg)
		if err == nil {
			m.mu.RLock()
			got := ""
			if plug := m.plugs[cfg.plugKey()]; plug != nil {
				got = plug.relayState(1)
			}
			m.mu.RUnlock()
			if got == wantState {
				return nil
			}
			err = fmt.Errorf("ESPHome did not switch (reported %s)", got)
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
