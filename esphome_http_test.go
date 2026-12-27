package main

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

// fakeESPHome is an ESPHome web server with one switch and one power sensor.
// With legacy set it names them in URLs by object ID, as firmware before 2026.1
// did. With both set it takes the name and the object ID, as 2026.1 to 2026.6 do.
type fakeESPHome struct {
	mu       sync.Mutex
	on       bool
	legacy   bool
	both     bool
	digest   bool   // auth: type: digest, where a Basic login is refused
	nonce    string // the digest nonce in force
	lastNC   string // the last request count taken with that nonce
	device   string // the sub-device the switch belongs to
	name     string // the switch's name, "Printer Plug" when empty
	reading  string // the sensor's whole JSON, in place of sensor and value
	failGets int    // how many reads of the switch fail before one is answered
	bare401  bool   // every request is refused with no login asked for
	basic    bool   // a request came with a Basic login
	user     string
	password string
	sensor   string // the sensor's state text, such as "95.3 W"
	value    float64
	refuse   bool // the switch keeps its state, as a locked one would
	requests []string
}

func (f *fakeESPHome) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if _, _, ok := r.BasicAuth(); ok {
		f.basic = true
	}
	if f.bare401 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.digest {
		if !f.digestOK(r) {
			w.Header().Set("WWW-Authenticate", `Digest realm="Login Required", qop="auth", nonce="`+f.nonce+`", opaque="0paque"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	} else if f.password != "" {
		if u, p, ok := r.BasicAuth(); !ok || u != f.user || p != f.password {
			w.Header().Set("WWW-Authenticate", `Basic realm="Login Required"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	// ESPHome decodes the whole path before it takes it apart, and reads a
	// plus sign as a space.
	path, _ := url.QueryUnescape(r.URL.EscapedPath())
	sw, sensor := "/switch/Printer Plug", "/sensor/Printer Power"
	if f.name != "" {
		sw = "/switch/" + f.name
	}
	if f.device != "" {
		sw = strings.Replace(sw, "/switch/", "/switch/"+f.device+"/", 1)
	}
	if f.both {
		path = strings.Replace(path, "/switch/printer_plug", sw, 1)
	}
	if f.legacy {
		sw, sensor = "/switch/printer_plug", "/sensor/printer_power"
	}
	switch {
	case path == sw && r.Method == http.MethodGet && f.failGets > 0:
		f.failGets--
		http.Error(w, "busy", http.StatusServiceUnavailable)
	case path == sw && r.Method == http.MethodGet:
		state := "OFF"
		if f.on {
			state = "ON"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "switch/Printer Plug", "state": state, "value": f.on})
	case (path == sw+"/turn_on" || path == sw+"/turn_off") && r.Method == http.MethodPost:
		if !f.refuse {
			f.on = strings.HasSuffix(path, "/turn_on")
		}
	case path == sensor && r.Method == http.MethodGet && f.reading != "":
		_, _ = w.Write([]byte(f.reading))
	case path == sensor && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sensor/Printer Power", "state": f.sensor, "value": f.value})
	default:
		http.NotFound(w, r)
	}
}

var digestParam = regexp.MustCompile(`(\w+)="?([^",]*)"?`)

// digestOK checks a Digest login the way ESPHome does, and takes each request
// count of a nonce once.
func (f *fakeESPHome) digestOK(r *http.Request) bool {
	sent, found := strings.CutPrefix(r.Header.Get("Authorization"), "Digest ")
	if !found {
		return false
	}
	p := map[string]string{}
	for _, kv := range digestParam.FindAllStringSubmatch(sent, -1) {
		p[kv[1]] = kv[2]
	}
	sum := func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) }
	want := sum(sum(f.user+":"+p["realm"]+":"+f.password) + ":" + p["nonce"] + ":" + p["nc"] + ":" + p["cnonce"] + ":" + p["qop"] + ":" + sum(r.Method+":"+r.RequestURI))
	if p["username"] != f.user || p["uri"] != r.RequestURI || p["nonce"] != f.nonce || p["opaque"] != "0paque" ||
		p["cnonce"] == "" || p["nc"] <= f.lastNC || p["response"] != want {
		return false
	}
	f.lastNC = p["nc"]
	return true
}

func startESPHome(t *testing.T, fake *fakeESPHome) (*module, DeviceConfig) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return newModule(nil), espHomeCfg(srv.URL)
}

// onePrinter is the server's device API with printers that are connected and idle.
type onePrinter struct{}

func (onePrinter) Call(_ context.Context, method wirerpc.Method, _ any) (json.RawMessage, error) {
	switch method {
	case deviceapi.MethodGet:
		return json.RawMessage(`{"kind":"printer","id":"p1","name":"MK4","connected":true,"state":{"/state":"IDLE"}}`), nil
	case deviceapi.MethodJobs:
		return json.RawMessage(`{}`), nil
	default:
		return nil, fmt.Errorf("unexpected call of %s", method)
	}
}

func espHomeCfg(host string) DeviceConfig {
	return normalizeDeviceConfig(DeviceConfig{
		Driver:             DriverESPHomeHTTP,
		HTTPHost:           host,
		ESPHomeSwitch:      "Printer Plug",
		ESPHomePowerSensor: "Printer Power",
	})
}

func TestESPHomeHTTPDriverSwitchesAndReads(t *testing.T) {
	fake := &fakeESPHome{sensor: "95.3 W", value: 95.3}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	m := newModule(nil)
	cfg := espHomeCfg(srv.URL)
	if !cfg.configured() || !cfg.usesHTTP() || cfg.Mode != "http" || cfg.relayIndex() != 1 {
		t.Fatalf("unexpected normalized config: %+v", cfg)
	}
	if err := m.pollESPHomeHTTPPlug(context.Background(), cfg); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if err := m.switchDevicePower(context.Background(), cfg, true); err != nil {
		t.Fatalf("switch on: %v", err)
	}
	m.mu.RLock()
	p := m.plugs[cfg.plugKey()]
	m.mu.RUnlock()
	if p == nil || p.relayState(1) != "ON" || p.Online == nil || !*p.Online || p.PowerWatts == nil || *p.PowerWatts != 95.3 || p.Driver != DriverESPHomeHTTP {
		t.Fatalf("unexpected telemetry after switching on: %+v", p)
	}
	if err := m.switchDevicePower(context.Background(), cfg, false); err != nil {
		t.Fatalf("switch off: %v", err)
	}
	m.mu.RLock()
	state := m.plugs[cfg.plugKey()].relayState(1)
	m.mu.RUnlock()
	if state != "OFF" || fake.on {
		t.Fatalf("plug reports %s, device on=%v, want OFF", state, fake.on)
	}
}

func TestESPHomeHTTPLegacyObjectIDAndKilowatts(t *testing.T) {
	fake := &fakeESPHome{legacy: true, sensor: "0.12 kW", value: 0.12}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	m := newModule(nil)
	cfg := espHomeCfg(srv.URL)
	if err := m.switchESPHomeHTTPPlugVerified(context.Background(), cfg, true); err != nil {
		t.Fatalf("switch on through object IDs: %v", err)
	}
	m.mu.RLock()
	p := m.plugs[cfg.plugKey()]
	m.mu.RUnlock()
	if p == nil || p.relayState(1) != "ON" || p.PowerWatts == nil || *p.PowerWatts != 120 {
		t.Fatalf("unexpected legacy telemetry: %+v", p)
	}

	// Once the object ID answered, the name is not asked first again.
	fake.mu.Lock()
	fake.requests = nil
	fake.mu.Unlock()
	if err := m.pollESPHomeHTTPPlug(context.Background(), cfg); err != nil {
		t.Fatalf("poll: %v", err)
	}
	fake.mu.Lock()
	got := strings.Join(fake.requests, ", ")
	fake.mu.Unlock()
	if got != "GET /switch/printer_plug, GET /sensor/printer_power" {
		t.Fatalf("a poll of a legacy plug asked %s", got)
	}
}

func TestESPHomeHTTPAuthAndFailures(t *testing.T) {
	fake := &fakeESPHome{user: "esp", password: "s3cret", sensor: "10 W", value: 10}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	m := newModule(nil)

	noPass := espHomeCfg(srv.URL)
	if err := m.pollESPHomeHTTPPlug(context.Background(), noPass); err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("poll without a password: %v, want an authentication error", err)
	}
	m.mu.RLock()
	p := m.plugs[noPass.plugKey()]
	m.mu.RUnlock()
	if p == nil || p.Online == nil || *p.Online {
		t.Fatalf("a plug that refused us should be offline: %+v", p)
	}

	withPass := noPass
	withPass.HTTPUser, withPass.HTTPPassword = "esp", "s3cret"
	if err := m.pollESPHomeHTTPPlug(context.Background(), withPass); err != nil {
		t.Fatalf("poll with the password: %v", err)
	}

	wrongName := withPass
	wrongName.ESPHomeSwitch = "Nope"
	if err := m.pollESPHomeHTTPPlug(context.Background(), wrongName); err == nil || !strings.Contains(err.Error(), "no switch with this name") {
		t.Fatalf("poll of a missing switch: %v", err)
	}

	fake.mu.Lock()
	fake.refuse = true
	fake.mu.Unlock()
	if err := m.switchESPHomeHTTPPlugVerified(context.Background(), withPass, true); err == nil || !strings.Contains(err.Error(), "did not switch") {
		t.Fatalf("switch of a plug that stays off: %v", err)
	}
}

func TestESPHomeHTTPConfig(t *testing.T) {
	for raw, want := range map[string]string{
		"Printer Plug":    "Printer Plug",
		" switch/Relay ":  "Relay",
		"Switch-1":        "Switch-1",
		"switch/Switch-1": "Switch-1",
		"Switch/Relay":    "Relay",
		"":                "",
	} {
		if got := normalizeESPHomeEntity(raw, "switch"); got != want {
			t.Errorf("normalizeESPHomeEntity(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := espHomeObjectID("Printer Plug (2)"); got != "printer_plug__2_" {
		t.Errorf("object ID = %q", got)
	}

	// Without a switch name nothing is set up.
	none := normalizeDeviceConfig(DeviceConfig{Driver: DriverESPHomeHTTP, HTTPHost: "192.168.1.50"})
	if none.configured() || none.Driver != "" || none.HTTPHost != "" {
		t.Fatalf("a config without a switch should be cleared: %+v", none)
	}

	// Two switches of one device are two plugs.
	a := espHomeCfg("192.168.1.50")
	b := a
	b.ESPHomeSwitch = "Second Relay"
	b = normalizeDeviceConfig(b)
	if a.plugKey() == b.plugKey() || !strings.HasPrefix(a.plugKey(), "esphomehttp:") || !isDriverPrefixedKey(a.plugKey()) {
		t.Fatalf("plug keys %q and %q", a.plugKey(), b.plugKey())
	}

	// Another driver drops the ESPHome fields.
	other := normalizeDeviceConfig(DeviceConfig{Driver: DriverShellyHTTP, HTTPHost: "192.168.1.51", ESPHomeSwitch: "Relay"})
	if other.ESPHomeSwitch != "" || other.ESPHomePowerSensor != "" {
		t.Fatalf("a Shelly config kept ESPHome fields: %+v", other)
	}
}

func TestESPHomeHTTPConfigRoute(t *testing.T) {
	fake := &fakeESPHome{sensor: "5 W", value: 5}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	access := &accessFake{allow: map[string]bool{actionConfigureResource: true, actionOperate: true}}
	m := guardedModule(t, "user:manager", access)
	m.devices = deviceapi.NewClient(onePrinter{})
	m.listPrinters = func(context.Context) (map[string]string, error) {
		return map[string]string{"p1": "MK4", "p2": "XL"}, nil
	}

	missing := `{"driver":"esphome_http","mode":"http","http_host":"` + srv.URL + `","tasmota_topic":"","auto_off_after_print":false}`
	if rec := serve(m, http.MethodPut, "/devices/p1/config", missing); rec.Code != http.StatusBadRequest {
		t.Fatalf("a config without a switch answered %d: %s", rec.Code, rec.Body.String())
	}
	if _, saved := m.configs["p1"]; saved {
		t.Fatal("a config without a switch was saved")
	}

	good := `{"driver":"esphome_http","mode":"http","http_host":"` + srv.URL + `","esphome_switch":"switch/Printer Plug","esphome_power_sensor":"Printer Power","tasmota_topic":"","auto_off_after_print":false}`
	rec := serve(m, http.MethodPut, "/devices/p1/config", good)
	if rec.Code != http.StatusOK {
		t.Fatalf("saving an ESPHome plug answered %d: %s", rec.Code, rec.Body.String())
	}
	var status statusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("the answer to a save is no status: %v", err)
	}
	if status.Config.ESPHomeSwitch != "Printer Plug" || status.Plug == nil || status.Plug.relayState(1) != "OFF" {
		t.Fatalf("the answer to a save holds %+v", status)
	}
	saved := m.configs["p1"]
	if saved.Driver != DriverESPHomeHTTP || saved.ESPHomeSwitch != "Printer Plug" || saved.ESPHomePowerSensor != "Printer Power" {
		t.Fatalf("saved %+v", saved)
	}
	m.mu.RLock()
	p := m.plugs[saved.plugKey()]
	m.mu.RUnlock()
	if p == nil || p.relayState(1) != "OFF" || p.PowerWatts == nil || *p.PowerWatts != 5 {
		t.Fatalf("the plug was not read on save: %+v", p)
	}

	// A second printer cannot take the same switch.
	if rec := serve(m, http.MethodPut, "/devices/p2/config", good); rec.Code != http.StatusConflict {
		t.Fatalf("a second printer on the same switch answered %d: %s", rec.Code, rec.Body.String())
	}
	// Nor under the other names the plug knows that switch by.
	for _, other := range []string{"printer_plug", "PRINTER PLUG", "switch-printer_plug"} {
		body := strings.Replace(good, "switch/Printer Plug", other, 1)
		if rec := serve(m, http.MethodPut, "/devices/p2/config", body); rec.Code != http.StatusConflict {
			t.Errorf("a second printer on the same switch, named %q, answered %d", other, rec.Code)
		}
	}
}

// The last reading must not stand once the sensor gives none: energy would go
// on counting from it.
func TestESPHomeHTTPDropsAReadingThatStoppedComing(t *testing.T) {
	for name, stop := range map[string]func(*fakeESPHome, *DeviceConfig){
		"the sensor is gone from the plug": func(_ *fakeESPHome, c *DeviceConfig) { c.ESPHomePowerSensor = "Gone" },
		"the sensor is taken off the form": func(_ *fakeESPHome, c *DeviceConfig) { c.ESPHomePowerSensor = "" },
		"the sensor has no value":          func(f *fakeESPHome, _ *DeviceConfig) { f.reading = `{"state":"NA","value":null}` },
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeESPHome{on: true, sensor: "250 W", value: 250}
			m, cfg := startESPHome(t, fake)
			if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			if p := plugOf(m, cfg); p.PowerWatts == nil || *p.PowerWatts != 250 {
				t.Fatalf("the first reading is %v, want 250", p.PowerWatts)
			}
			stop(fake, &cfg)
			if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err != nil {
				t.Fatalf("a missing reading failed the switch: %v", err)
			}
			p := plugOf(m, cfg)
			if p.PowerWatts != nil {
				t.Errorf("the plug still reads %v W", *p.PowerWatts)
			}
			m.mu.Lock()
			step := m.energyStepLocked(cfg, p, time.Now(), 10*time.Second, true)
			m.mu.Unlock()
			if !step.on || step.metered || step.wh != 0 {
				t.Errorf("energy counts on: %+v", step)
			}
		})
	}
}

func TestESPHomeHTTPReadsPowerOnlyInUnitsOfPower(t *testing.T) {
	for _, c := range []struct {
		reading string
		watts   float64
		ok      bool
		fault   bool
	}{
		{`{"state":"95.3 W","value":95.3}`, 95.3, true, false},
		{`{"state":"95.3","value":95.3}`, 95.3, true, false},
		{`{"state":"0.5 kW","value":0.5}`, 500, true, false},
		{`{"state":"1500 mW","value":1500}`, 1.5, true, false},
		{`{"state":"NA","value":null}`, 0, false, false},
		{`{"state":"230.1 V","value":230.1}`, 0, false, true},
		{`{"state":"1.2 kWh","value":1.2}`, 0, false, true},
	} {
		fake := &fakeESPHome{reading: c.reading}
		m, cfg := startESPHome(t, fake)
		if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		p := plugOf(m, cfg)
		if (p.PowerWatts != nil) != c.ok || (c.ok && *p.PowerWatts != c.watts) {
			t.Errorf("%s: reading present %v, want %v of %v W", c.reading, p.PowerWatts != nil, c.ok, c.watts)
		}
		if (p.LastError != "") != c.fault {
			t.Errorf("%s: the error is %q", c.reading, p.LastError)
		}
	}
}

func TestESPHomeHTTPSwitchStateFallsBackToItsText(t *testing.T) {
	if got, ok := espHomeSwitchState([]byte(`{"state":"ON","value":null}`)); !ok || got != "ON" {
		t.Errorf("a switch that says ON with no value reads %q, %v", got, ok)
	}
	if got, ok := espHomeSwitchState([]byte(`{"value":null}`)); ok {
		t.Errorf("a switch that says nothing reads %q", got)
	}
}

func TestESPHomeHTTPConfirmsASwitchDespiteAFailedRead(t *testing.T) {
	fake := &fakeESPHome{sensor: "1 W", value: 1, failGets: 1}
	m, cfg := startESPHome(t, fake)
	if err := m.switchDevicePower(t.Context(), cfg, true); err != nil {
		t.Fatalf("the plug switched, and the switch is reported as failed: %v", err)
	}
	if p := plugOf(m, cfg); p.Online == nil || !*p.Online || p.relayState(1) != "ON" {
		t.Fatalf("after the switch: %+v", p)
	}
}

func TestESPHomeHTTPDigestLogin(t *testing.T) {
	fake := &fakeESPHome{digest: true, nonce: "n1", user: "esp", password: "s3cret", sensor: "10 W", value: 10}
	m, cfg := startESPHome(t, fake)
	cfg.HTTPUser, cfg.HTTPPassword = "esp", "s3cret"
	if err := m.switchDevicePower(t.Context(), cfg, true); err != nil {
		t.Fatalf("switch with a digest login: %v", err)
	}
	if p := plugOf(m, cfg); p.PowerWatts == nil || *p.PowerWatts != 10 {
		t.Fatalf("after the switch: %+v", p)
	}
	if fake.basic {
		t.Error("the password itself was sent to a plug that asks for a digest")
	}

	// The challenge is kept, so a poll costs the plug no extra requests.
	fake.requests = nil
	if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(fake.requests) != 2 {
		t.Errorf("a later poll asked %v", fake.requests)
	}

	// A plug that restarted gives a new nonce.
	fake.nonce, fake.lastNC = "n2", ""
	if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err != nil {
		t.Fatalf("poll after the nonce changed: %v", err)
	}

	cfg.HTTPPassword = "wrong"
	if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("poll with a wrong password: %v", err)
	}
}

func TestESPHomeHTTPReachesSwitchesByTheirNames(t *testing.T) {
	for _, c := range []struct {
		typed string
		fake  *fakeESPHome
	}{
		{"Switch-1", &fakeESPHome{name: "Switch-1"}},
		{"switch/Switch-1", &fakeESPHome{name: "Switch-1"}},
		{"switch-1", &fakeESPHome{name: "switch-1"}},
		{"switch-printer_plug", &fakeESPHome{legacy: true}},
		{"Printer+Light", &fakeESPHome{name: "Printer+Light"}},
		{"Outlet 1/Relay", &fakeESPHome{device: "Outlet 1", name: "Relay"}},
		{"switch/Outlet 1/Relay", &fakeESPHome{device: "Outlet 1", name: "Relay"}},
		{"Zásuvka č. 1", &fakeESPHome{name: "Zásuvka č. 1"}},
	} {
		m, cfg := startESPHome(t, c.fake)
		cfg.ESPHomeSwitch, cfg.ESPHomePowerSensor = c.typed, ""
		cfg = normalizeDeviceConfig(cfg)
		if err := m.switchDevicePower(t.Context(), cfg, true); err != nil || !c.fake.on {
			t.Errorf("%q: %v, switched %v, asked %v", c.typed, err, c.fake.on, c.fake.requests)
		}
	}
}

func TestESPHomeHTTPPlugKeyIsOnePerSwitch(t *testing.T) {
	key := func(name string) string {
		cfg := espHomeCfg("192.168.1.50")
		cfg.ESPHomeSwitch = name
		return normalizeDeviceConfig(cfg).plugKey()
	}
	for _, same := range []string{"printer_plug", "switch/Printer Plug", "switch-printer_plug", "PRINTER PLUG"} {
		if key(same) != key("Printer Plug") {
			t.Errorf("%q and %q are one switch, with the keys %q and %q", same, "Printer Plug", key(same), key("Printer Plug"))
		}
	}
	// Names in another script all turn into underscores in an object ID.
	for _, pair := range [][2]string{{"开关1", "插座1"}, {"Outlet 1/Relay", "Outlet 2/Relay"}, {"Outlet 1/Relay", "Relay"}} {
		if key(pair[0]) == key(pair[1]) {
			t.Errorf("%q and %q are two switches with one key %q", pair[0], pair[1], key(pair[0]))
		}
	}
}

// The diagnostics file and the events say what failed and name no plug.
func TestESPHomeHTTPErrorsNameNoPlug(t *testing.T) {
	const secret = "Anna's office printer"
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := closed.URL
	closed.Close()
	for what, set := range map[string]func(*DeviceConfig){
		"switch": func(c *DeviceConfig) { c.ESPHomeSwitch = secret },
		"sensor": func(c *DeviceConfig) { c.ESPHomePowerSensor = secret },
		"no plug": func(c *DeviceConfig) {
			c.HTTPHost, c.ESPHomeSwitch = normalizeHTTPHost(gone), secret
		},
	} {
		m, cfg := startESPHome(t, &fakeESPHome{sensor: "1 W", value: 1})
		set(&cfg)
		_ = m.pollESPHomeHTTPPlug(t.Context(), cfg)
		m.configs["p1"] = cfg
		if p := plugOf(m, cfg); p.LastError == "" {
			t.Errorf("%s: no error is kept", what)
		}
		if text := diagText(t, m); strings.Contains(text, "Anna") || strings.Contains(text, "office") {
			t.Errorf("%s: the diagnostics file names the plug:\n%s", what, text)
		}
		if err := m.switchDevicePower(t.Context(), cfg, true); what != "sensor" && (err == nil || strings.Contains(m.scrubText(err.Error()), "office")) {
			t.Errorf("%s: the event would say %v", what, err)
		}
	}
}

// The page and the dialog name the switch, so that two switches of one plug
// can be told apart.
func TestESPHomeHTTPPlugIsNamedByItsSwitch(t *testing.T) {
	fake := &fakeESPHome{both: true, sensor: "1 W", value: 1}
	m, first := startESPHome(t, fake)
	second := first
	second.ESPHomeSwitch = "Second Relay"
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	gone := first
	gone.HTTPHost = normalizeHTTPHost(closed.URL)

	_ = m.pollESPHomeHTTPPlug(t.Context(), first)
	_ = m.pollESPHomeHTTPPlug(t.Context(), second)
	_ = m.pollESPHomeHTTPPlug(t.Context(), gone)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for cfg, want := range map[*DeviceConfig]string{&first: "Printer Plug", &second: "Second Relay", &gone: "Printer Plug"} {
		if got := m.plugSnapshotLocked(*cfg).FriendlyName; got != cfg.HTTPHost+" "+want {
			t.Errorf("the plug %s %s is named %q", cfg.HTTPHost, want, got)
		}
	}
}

// A plug that once asked for a digest is never sent the password itself.
func TestESPHomeHTTPNeverFallsBackToBasic(t *testing.T) {
	fake := &fakeESPHome{digest: true, nonce: "n1", user: "esp", password: "s3cret"}
	m, cfg := startESPHome(t, fake)
	cfg.HTTPUser, cfg.HTTPPassword, cfg.ESPHomePowerSensor = "esp", "s3cret", ""
	if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.digest = false // whatever now answers at that address offers Basic
	fake.mu.Unlock()
	if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err == nil {
		t.Error("a plug that turned to Basic was read")
	}
	if fake.basic {
		t.Error("the password was sent as Basic to a plug that had asked for a digest")
	}
}

// A plug whose YAML changed from a digest login to Basic works again once the
// password is typed again, and not after a save that only keeps it.
func TestESPHomeHTTPTypingThePasswordAgainForgetsTheLogin(t *testing.T) {
	fake := &fakeESPHome{user: "esp", password: "s3cret"} // it asks for Basic now
	_, cfg := startESPHome(t, fake)
	cfg.HTTPUser, cfg.HTTPPassword, cfg.ESPHomePowerSensor = "esp", "s3cret", ""
	m := guardedModule(t, "user:manager", &accessFake{allow: map[string]bool{actionConfigureResource: true, actionOperate: true}})
	m.devices = deviceapi.NewClient(onePrinter{})
	m.configs["p1"] = cfg
	host := strings.ToLower(cfg.httpBaseURL())
	m.espHomeLogins.Store(host, &espHomeLogin{digest: true, nonce: "n1"})

	// loginAfter saves the plug and says whether the login kept is a digest,
	// and whether the plug was sent a Basic one.
	loginAfter := func(password string, keep bool) (digest, basic bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"driver": "esphome_http", "http_host": cfg.HTTPHost, "esphome_switch": cfg.ESPHomeSwitch, "http_user": "esp", "http_password": password, "keep_http_password": keep, "tasmota_topic": ""})
		if rec := serve(m, http.MethodPut, "/devices/p1/config", string(body)); rec.Code != http.StatusOK {
			t.Fatalf("saving answered %d: %s", rec.Code, rec.Body)
		}
		login, ok := m.espHomeLogins.Load(host)
		if !ok {
			t.Fatal("no login is kept after the save")
		}
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return login.(*espHomeLogin).digest, fake.basic
	}

	if digest, basic := loginAfter("", true); !digest || basic {
		t.Errorf("a save that keeps the password: digest %v, sent as Basic %v", digest, basic)
	}
	if digest, basic := loginAfter("s3cret", false); digest || !basic {
		t.Errorf("after typing the password again: digest %v, sent as Basic %v", digest, basic)
	}
}

func TestESPHomeHTTPSendsNoPasswordUnasked(t *testing.T) {
	fake := &fakeESPHome{bare401: true}
	m, cfg := startESPHome(t, fake)
	cfg.HTTPPassword = "s3cret"
	if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("poll of a plug that asks for no known login: %v", err)
	}
	if fake.basic {
		t.Error("the password was sent to a plug that did not ask for it")
	}
}

// A digest header holds the user name in quotes, and ESP8266 splits it at
// commas, so a user name with either cannot log in.
func TestESPHomeHTTPRefusesAUserNameADigestCannotCarry(t *testing.T) {
	for _, user := range []string{`a"b`, "a,b"} {
		fake := &fakeESPHome{digest: true, nonce: "n1", user: user, password: "s3cret"}
		m, cfg := startESPHome(t, fake)
		cfg.HTTPUser, cfg.HTTPPassword = user, "s3cret"
		if err := m.pollESPHomeHTTPPlug(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "user name cannot hold") {
			t.Errorf("%q: poll answered %v", user, err)
		}

		access := &accessFake{allow: map[string]bool{actionConfigureResource: true, actionOperate: true}}
		g := guardedModule(t, "user:manager", access)
		g.devices = deviceapi.NewClient(onePrinter{})
		body, _ := json.Marshal(map[string]any{"driver": "esphome_http", "http_host": cfg.HTTPHost, "esphome_switch": "Relay", "http_user": user, "http_password": "x", "tasmota_topic": ""})
		if rec := serve(g, http.MethodPut, "/devices/p1/config", string(body)); rec.Code != http.StatusBadRequest {
			t.Errorf("%q: saving answered %d", user, rec.Code)
		}
	}
}
