package fleetrepo

import (
	"crypto/mldsa"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/release"
)

func TestConfProfiles(t *testing.T) {
	pub, key := newKey(t)
	for text, want := range map[string]Profile{
		"FLEET_RELEASE = sample/1\nFLEET_DESCRIPTION = for the lab\nsite = here\nSETTABLE_ATTRS_OWNER = slots\n": {
			Release: "sample/1", Description: "for the lab", Values: map[string]string{"site": "here"}, OwnerMaySet: []string{"slots"}},
		"# a comment\n\n  fleet_release\t=\tsample/1  \nSITE = here\nSlots = 2 * 2\n": {
			Release: "sample/1", Values: map[string]string{"site": "here", "slots": "4"}},
		"FLEET_RELEASE = sample/1\nsite = here\nslots = 2 * $(MINUTE) / 60\n": {
			Release: "sample/1", Values: map[string]string{"site": "here", "slots": "2"}},
		"FLEET_RELEASE = sample/1\nsite = here\nSETTABLE_ATTRS_OWNER = s*\n": {
			Release: "sample/1", Values: map[string]string{"site": "here"}, OwnerMaySet: []string{"site", "slots"}},
		"FLEET_RELEASE = sample/1\nSETTABLE_ATTRS_OWNER = SITE, slots site\n": {
			Release: "sample/1", OwnerMaySet: []string{"site", "slots"}},
	} {
		files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "profiles/p.conf": []byte(text)}
		s, err := Parse("c", files, []*mldsa.PublicKey{pub})
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		want.File = "profiles/p.conf"
		if got := s.Profiles["p"]; !reflect.DeepEqual(*got, want) {
			t.Errorf("%q:\n got %+v\nwant %+v", text, *got, want)
		}
	}
}

func TestConfProfileRefusals(t *testing.T) {
	pub, key := newKey(t)
	const head = "FLEET_RELEASE = sample/1\n"
	for name, tc := range map[string]struct{ text, want string }{
		"include a file":   {"include : /etc/passwd\n" + head, "want include : NAME"},
		"include command":  {head + "include command : /bin/true\n", "include is not allowed"},
		"if":               {head + "if true\nsite = a\nendif\n", "if is not allowed"},
		"use":              {head + "use ROLE : Execute\n", "use is not allowed"},
		"a directive name": {head + "if = 1\n", "HTCondor's word"},
		"environment":      {head + "site = $ENV(HOME)\n", "'$' is allowed only"},
		"a function":       {head + "slots = $INT(2)\n", "'$' is allowed only"},
		"another macro":    {head + "site = $(FULL_HOSTNAME)\n", "$(FULL_HOSTNAME)"},
		"a default":        {head + "site = $(site:x)\n", "'$' is allowed only"},
		"continued":        {head + "site = a \\\n", "would continue it"},
		"carriage return":  {head + "site = a\r\n", "control characters"},
		"nul":              {head + "site = a\x00\n", "control characters"},
		"not utf-8":        {head + "site = \xff\n", "not UTF-8"},
		"subsystem":        {head + "STARTD.site = a\n", "want NAME = value"},
		"colon":            {head + "site := a\n", "want NAME = value"},
		"nothing":          {head + "=\n", "want NAME = value"},
		"twice":            {head + "site = a\nSITE = b\n", "also set on line 2"},
		"release twice":    {head + "fleet_release = sample/1\n", "also set on line 1"},
		"self":             {head + "site = $(site)x\n", "only an expression may refer to itself"},
		"no release":       {"site = a\n", "FLEET_RELEASE is required"},
		"unknown release":  {"FLEET_RELEASE = sample/9\nsite = a\n", `release "sample/9" is not in this commit`},
		"release refers":   {"FLEET_RELEASE = sample/$(MINUTE)\nsite = a\n", "may not refer to anything"},
		"undeclared":       {head + "site = a\nx = 1\n", "does not declare x"},
		"too many":         {head + "site = a\nslots = 9\n", "slots"},
		"not a number":     {head + "site = a\nslots = two\n", `"two" is not an integer`},
		"a fraction":       {head + "site = a\nslots = 1.5\n", "not an integer"},
		"bad string":       {head + "site = a b\n", "does not match"},
		"missing":          {head, "site: needs a value"},
		"owner unknown":    {head + "site = a\nSETTABLE_ATTRS_OWNER = x*\n", `"x*" matches no variable`},
		"owner pattern":    {head + "site = a\nSETTABLE_ATTRS_OWNER = s?te\n", "matches no variable"},
		"owner refers":     {head + "site = a\nSETTABLE_ATTRS_OWNER = $(MINUTE)\n", "may not refer"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "profiles/p.conf": []byte(tc.text)}
			_, err := Parse("c", files, []*mldsa.PublicKey{pub})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "profiles/p.conf") {
				t.Fatalf("err = %v, want one with %q", err, tc.want)
			}
		})
	}
}

// signedRelease is r, signed, as a file of releases/.
func signedRelease(t *testing.T, key *mldsa.PrivateKey, r *release.Release) []byte {
	t.Helper()
	e, err := release.Sign(r, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A profile takes the settings of the profiles it includes, in order, and its
// own lines win.
func TestConfProfileIncludes(t *testing.T) {
	pub, key := newKey(t)
	knobs := &release.Release{
		Format: release.FormatConf, Name: "k", Version: "1",
		Variables: map[string]release.Variable{
			"START": {Type: release.TypeExpr, Default: ptr("$(START)")},
			"site":  {Type: "string", Default: ptr("x")},
			"slots": {Type: "int", Default: ptr("1")},
		},
		Components: []release.Component{{
			Name: "main", Image: "example.org/x@sha256:" + strings.Repeat("a", 64), Network: "none", ConfigDir: "/etc/x",
			Files: []release.File{{Path: "40-profile.conf", Layer: release.LayerProfile}},
		}},
	}
	files := map[string][]byte{
		"releases/a.json": signed(t, key, "1"),
		"releases/k.json": signedRelease(t, key, knobs),
		"profiles/default.conf": []byte("FLEET_RELEASE = sample/1\nFLEET_DESCRIPTION = the default\nsite = here\nslots = 2\n" +
			"SETTABLE_ATTRS_OWNER = slots\n"),
		"profiles/small.conf":   []byte("# smaller\ninclude : default.conf\n\nFLEET_DESCRIPTION = small ones\nslots = 2 * 2\n"),
		"profiles/smaller.conf": []byte("INCLUDE:small.conf\nslots = 1\n"),
		"profiles/there.conf":   []byte("FLEET_RELEASE = sample/1\nsite = there\n"),
		"profiles/both.conf":    []byte("include : default.conf\ninclude : there.conf\n"),
		"profiles/demo.conf":    []byte("FLEET_RELEASE = k/1\nSTART = $(START) && (TARGET.WantDemo =?= true)\n"),
		"profiles/demo-gpu.conf": []byte("include : demo.conf\nstart = $(start) && (TARGET.RequestGPUs > 0)\n" +
			"SETTABLE_ATTRS_OWNER = START\n"),
		"profiles/gpu.conf":          []byte("FLEET_RELEASE = k/1\nSTART = $(START) && (TARGET.RequestGPUs > 0)\n"),
		"profiles/demo-and-gpu.conf": []byte("include : demo.conf\ninclude : gpu.conf\n"),
		"profiles/middle.conf":       []byte("site = mine\ninclude : default.conf\n"),
		"profiles/open.conf":         []byte("include : default.conf\nFLEET_RELEASE = k/1\nSTART = TARGET.Open && $(START)\n"),
	}
	s, err := Parse("c", files, []*mldsa.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]Profile{
		"small": {Release: "sample/1", Description: "small ones", Values: map[string]string{"site": "here", "slots": "4"},
			OwnerMaySet: []string{"slots"}},
		"smaller": {Release: "sample/1", Description: "small ones", Values: map[string]string{"site": "here", "slots": "1"},
			OwnerMaySet: []string{"slots"}},
		"both": {Release: "sample/1", Description: "the default", Values: map[string]string{"site": "there", "slots": "2"},
			OwnerMaySet: []string{"slots"}},
		"demo-gpu": {Release: "k/1", Values: map[string]string{
			"START": "$(START) && (TARGET.WantDemo =?= true) && (TARGET.RequestGPUs > 0)"}, OwnerMaySet: []string{"START"}},
		// The second include builds on the first, as HTCondor reads them.
		"demo-and-gpu": {Release: "k/1", Values: map[string]string{
			"START": "$(START) && (TARGET.WantDemo =?= true) && (TARGET.RequestGPUs > 0)"}},
		// An include where it is, as HTCondor reads it: later lines win.
		"middle": {Release: "sample/1", Description: "the default", Values: map[string]string{"site": "here", "slots": "2"},
			OwnerMaySet: []string{"slots"}},
		// A value that refers to itself with nothing included before it
		// refers to the release's, as without include.
		"open": {Release: "k/1", Description: "the default", Values: map[string]string{"site": "here", "slots": "2", "START": "TARGET.Open && $(START)"},
			OwnerMaySet: []string{"slots"}},
	} {
		want.File = "profiles/" + name + ".conf"
		if got := s.Profiles[name]; got == nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}
}

func TestConfProfileIncludeRefusals(t *testing.T) {
	pub, key := newKey(t)
	const base = "FLEET_RELEASE = sample/1\nsite = here\n"
	other := testRelease("1")
	other.Name = "other"
	delete(other.Variables, "site")
	other.Components[0].Env = map[string]string{"SLOTS": "{{slots}}"}
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"missing":       {map[string]string{"p": "include : nowhere.conf\n"}, "there is no profile in HTCondor configuration profiles/nowhere.conf"},
		"json":          {map[string]string{"p": "include : j.conf\n"}, "there is no profile in HTCondor configuration profiles/j.conf"},
		"cycle":         {map[string]string{"p": "include : q.conf\n" + base, "q": "include : p.conf\n"}, "profiles include each other: p, q, p"},
		"itself":        {map[string]string{"p": "include : p.conf\n" + base}, "profiles include each other: p, p"},
		"twice":         {map[string]string{"p": "include : b.conf\ninclude : b.conf\n", "b": base}, "b.conf is included twice"},
		"no extension":  {map[string]string{"p": "include : b\n", "b": base}, "want include : NAME.conf"},
		"a path":        {map[string]string{"p": "include : ../b.conf\n", "b": base}, "want include : NAME.conf"},
		"a directory":   {map[string]string{"p": "include : x/b.conf\n", "b": base}, "want include : NAME.conf"},
		"nothing":       {map[string]string{"p": "include :\n" + base}, "want include : NAME.conf"},
		"ifexist":       {map[string]string{"p": "include ifexist : b.conf\n", "b": base}, "include is not allowed"},
		"command":       {map[string]string{"p": "include command : b.conf\n", "b": base}, "include is not allowed"},
		"broken":        {map[string]string{"p": "include : b.conf\n", "b": base + "if true\n"}, "include : b.conf: profile b has problems of its own"},
		"int self":      {map[string]string{"p": "include : b.conf\nslots = $(slots) + 1\n", "b": base + "slots = 2\n"}, "only an expression may refer to itself"},
		"self twice":    {map[string]string{"p": "FLEET_RELEASE = sample/1\nsite = $(site)$(site)\n"}, "site may refer to itself once"},
		"diamond":       {map[string]string{"p": "include : a.conf\ninclude : b.conf\n", "a": "include : d.conf\n", "b": "include : d.conf\n", "d": base}, "d.conf is included twice, also by a.conf"},
		"same again":    {map[string]string{"p": "include : a.conf\ninclude : d.conf\n", "a": "include : d.conf\n", "d": base}, "d.conf is included twice, also by a.conf"},
		"nested where":  {map[string]string{"p": "include : a.conf\n", "a": "# a\ninclude : nowhere.conf\n"}, "line 2 of profiles/a.conf: there is no profile"},
		"other release": {map[string]string{"p": "include : b.conf\nFLEET_RELEASE = other/1\n", "b": base}, "line 2 of profiles/b.conf: release other/1 does not declare site"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "releases/o.json": signedRelease(t, key, other),
				"profiles/j.json": []byte(`{"release": "sample/1", "values": {"site": "here"}}`)}
			for n, text := range tc.files {
				files["profiles/"+n+".conf"] = []byte(text)
			}
			_, err := Parse("c", files, []*mldsa.PublicKey{pub})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "profiles/p.conf") {
				t.Fatalf("err = %v, want one with %q", err, tc.want)
			}
		})
	}
}

// Includes may not go deeper than maxIncludeDepth, a value that refers to
// itself grows by its own line at each one, and no profile is read past
// maxFile bytes.
func TestConfProfileIncludeLimits(t *testing.T) {
	pub, key := newKey(t)
	knobs := &release.Release{
		Format: release.FormatConf, Name: "k", Version: "1",
		Variables: map[string]release.Variable{"START": {Type: release.TypeExpr, Default: ptr("$(START)")}},
		Components: []release.Component{{
			Name: "main", Image: "example.org/x@sha256:" + strings.Repeat("a", 64), Network: "none", ConfigDir: "/etc/x",
			Files: []release.File{{Path: "40-profile.conf", Layer: release.LayerProfile}},
		}},
	}
	parse := func(files map[string]string) (*Snapshot, error) {
		all := map[string][]byte{"releases/k.json": signedRelease(t, key, knobs)}
		for n, text := range files {
			all["profiles/"+n+".conf"] = []byte(text)
		}
		return Parse("c", all, []*mldsa.PublicKey{pub})
	}
	chain := func(depth int) map[string]string {
		files := map[string]string{"p0": "FLEET_RELEASE = k/1\nSTART = $(START) && (TARGET.N >= 0)\n"}
		for i := 1; i <= depth; i++ {
			files[fmt.Sprintf("p%d", i)] = fmt.Sprintf("include : p%d.conf\nSTART = $(START) && (TARGET.N >= %d)\n", i-1, i)
		}
		return files
	}
	s, err := parse(chain(maxIncludeDepth))
	if err != nil {
		t.Fatalf("a chain %d deep: %v", maxIncludeDepth, err)
	}
	want := "$(START)"
	for i := 0; i <= maxIncludeDepth; i++ {
		want += fmt.Sprintf(" && (TARGET.N >= %d)", i)
	}
	if got := s.Profiles[fmt.Sprintf("p%d", maxIncludeDepth)].Values["START"]; got != want {
		t.Fatalf("START = %q, want %q", got, want)
	}
	if _, err := parse(chain(maxIncludeDepth + 1)); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("more than %d deep", maxIncludeDepth)) {
		t.Fatalf("a chain %d deep: %v", maxIncludeDepth+1, err)
	}
	big := chain(1)
	big["p0"] += "# " + strings.Repeat("x", maxFile) + "\n"
	if _, err := parse(big); err == nil || !strings.Contains(err.Error(), "MaxSourceBytes") {
		t.Fatalf("a profile of more than %d bytes: %v", maxFile, err)
	}
}

// A name that HTCondor would read as either of two variables is refused.
func TestConfAmbiguousName(t *testing.T) {
	r := testRelease("1")
	r.Variables["SITE"] = release.Variable{Type: "string", Default: ptr("x")}
	if _, _, ok := r.Lookup("site"); ok {
		t.Fatal("site is found though SITE is a variable too")
	}
	if n, _, ok := r.Lookup("SLOTS"); !ok || n != "slots" {
		t.Fatalf("%q %v", n, ok)
	}
}

func TestBothForms(t *testing.T) {
	pub, key := newKey(t)
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"profile": {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample/1\nsite = a\n", "profiles/p.json": goodProfile},
			"keep one of the two"},
		"a bad profile": {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample/9\n", "profiles/p.json": goodProfile},
			"keep one of the two"},
		"fleet": {map[string]string{"fleet.conf": "", "fleet.json": "{}"}, "fleet.json is there as well"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string][]byte{"releases/a.json": signed(t, key, "1")}
			for k, v := range tc.files {
				files[k] = []byte(v)
			}
			_, err := Parse("c", files, []*mldsa.PublicKey{pub})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one with %q", err, tc.want)
			}
		})
	}
}

func TestFleetConf(t *testing.T) {
	pub, key := newKey(t)
	day := config.Duration(24 * time.Hour)
	for text, want := range map[string]Fleet{
		"":                           {Updates: Updates{Offer: true, Spread: day, StopAfter: 3}},
		"# nothing\n":                {Updates: Updates{Offer: true, Spread: day, StopAfter: 3}},
		"FLEET_UPDATE_OFFER = false": {Updates: Updates{Spread: day, StopAfter: 3}},
		"FLEET_UPDATE_OFFER = FALSE": {Updates: Updates{Spread: day, StopAfter: 3}},
		"FLEET_UPDATE_PROFILES = p":  {Updates: Updates{Offer: true, OnlyProfiles: []string{"p"}, Spread: day, StopAfter: 3}},
		"FLEET_UPDATE_SPREAD = 2h\nFLEET_UPDATE_STOP_AFTER = 3 * 3\n": {
			Updates: Updates{Offer: true, Spread: config.Duration(2 * time.Hour), StopAfter: 9}},
		"FLEET_UPDATE_SPREAD = 1h30m\n":          {Updates: Updates{Offer: true, Spread: config.Duration(90 * time.Minute), StopAfter: 3}},
		"fleet_default_profile = p\n":            {DefaultProfile: "p", Updates: Updates{Offer: true, Spread: day, StopAfter: 3}},
		"FLEET_RELEASE_VERSION = v0.1.1-rc.14\n": {ReleaseVersion: "v0.1.1-rc.14", Updates: Updates{Offer: true, Spread: day, StopAfter: 3}},
	} {
		files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "profiles/p.json": []byte(goodProfile),
			"fleet.conf": []byte(text)}
		s, err := Parse("c", files, []*mldsa.PublicKey{pub})
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		want.File, want.conf = "fleet.conf", true
		if !reflect.DeepEqual(s.Fleet, want) {
			t.Errorf("%q:\n got %+v\nwant %+v", text, s.Fleet, want)
		}
	}
	for text, want := range map[string]string{
		"FLEET_UPDATE_SPREAD = 7200":         "FLEET_UPDATE_SPREAD",
		"FLEET_UPDATE_SPREAD = 2 * $(HOUR)":  "FLEET_UPDATE_SPREAD",
		"FLEET_UPDATE_SPREAD = 2H":           "FLEET_UPDATE_SPREAD",
		"FLEET_UPDATE_SPREAD = 1d":           "FLEET_UPDATE_SPREAD",
		"FLEET_UPDATE_SPREAD = 1m":           "FLEET_UPDATE_SPREAD must be between",
		"FLEET_UPDATE_SPREAD = 721h":         "FLEET_UPDATE_SPREAD must be between",
		"FLEET_UPDATE_PROFILES =":            "FLEET_UPDATE_PROFILES is empty",
		"FLEET_UPDATE_PROFILES = q":          `FLEET_UPDATE_PROFILES names "q"`,
		"FLEET_UPDATE_STOP_AFTER = 0":        "FLEET_UPDATE_STOP_AFTER must be at least 1",
		"FLEET_UPDATE_STOP_AFTER = many":     "FLEET_UPDATE_STOP_AFTER",
		"FLEET_UPDATE_STOP_AFTER = 1 << 40":  "FLEET_UPDATE_STOP_AFTER",
		"FLEET_UPDATE_OFFER = maybe":         "FLEET_UPDATE_OFFER",
		"FLEET_UPDATE_OFFRE = false":         "FLEET_UPDATE_OFFRE is not a setting of fleet.conf",
		"FLEET_DEFAULT_PROFILE = nope":       `FLEET_DEFAULT_PROFILE names "nope"`,
		"FLEET_DEFAULT_PROFILE = $(MINUTE)p": `FLEET_DEFAULT_PROFILE names "60p"`,
		"include : other.conf":               "include is not allowed",
	} {
		files := map[string][]byte{"releases/a.json": signed(t, key, "1"), "profiles/p.json": []byte(goodProfile),
			"fleet.conf": []byte(text + "\n")}
		_, err := Parse("c", files, []*mldsa.PublicKey{pub})
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "fleet.conf") {
			t.Errorf("%q: err = %v, want one with %q", text, err, want)
		}
	}
}

func TestFleetConfWindows(t *testing.T) {
	pub, key := newKey(t)
	w := testRelease("w")
	w.Host = release.HostWSL
	e, err := release.Sign(w, key)
	if err != nil {
		t.Fatal(err)
	}
	signedW, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"w":    "",
		"p":    `FLEET_DEFAULT_PROFILE_WSL names "p", whose release sample/1 is not for Windows PCs`,
		"nope": `FLEET_DEFAULT_PROFILE_WSL names "nope"`,
	} {
		s, err := Parse("c", map[string][]byte{"releases/a.json": signed(t, key, "1"), "releases/w.json": signedW,
			"profiles/p.json": []byte(goodProfile), "profiles/w.conf": []byte("FLEET_RELEASE = sample/w\nsite = a\n"),
			"fleet.conf": []byte("FLEET_DEFAULT_PROFILE = p\nFLEET_DEFAULT_PROFILE_WSL = " + value + "\n")}, []*mldsa.PublicKey{pub})
		switch {
		case want != "":
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want one with %q", value, err, want)
			}
		case err != nil:
			t.Errorf("%s: %v", value, err)
		case s.Fleet.DefaultProfileWSL != value || s.Fleet.DefaultProfile != "p":
			t.Errorf("%s: %+v", value, s.Fleet)
		}
	}
}

func TestFleetConfMac(t *testing.T) {
	pub, key := newKey(t)
	m := &release.Release{
		Format: release.Format, Name: "sample", Version: "m", Platform: "darwin/arm64",
		Variables:  map[string]release.Variable{"site": {Type: "string"}},
		Components: []release.Component{{Name: "main", Kind: release.KindProcess, Program: "/opt/x/bin/x", Env: map[string]string{"SITE": "{{site}}"}}},
	}
	e, err := release.Sign(m, key)
	if err != nil {
		t.Fatal(err)
	}
	signedM, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"m":    "",
		"p":    `FLEET_DEFAULT_PROFILE_MAC names "p", whose release sample/1 is not for Macs`,
		"nope": `FLEET_DEFAULT_PROFILE_MAC names "nope"`,
	} {
		s, err := Parse("c", map[string][]byte{"releases/a.json": signed(t, key, "1"), "releases/m.json": signedM,
			"profiles/p.json": []byte(goodProfile), "profiles/m.conf": []byte("FLEET_RELEASE = sample/m\nsite = a\n"),
			"fleet.conf": []byte("FLEET_DEFAULT_PROFILE = p\nFLEET_DEFAULT_PROFILE_MAC = " + value + "\n")}, []*mldsa.PublicKey{pub})
		switch {
		case want != "":
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want one with %q", value, err, want)
			}
		case err != nil:
			t.Errorf("%s: %v", value, err)
		case s.Fleet.DefaultProfileMac != value || s.Fleet.DefaultProfile != "p":
			t.Errorf("%s: %+v", value, s.Fleet)
		}
	}
}

// git hands .conf files under profiles/ and fleet.conf to Parse, and no
// other .conf files.
func TestReadsConfFiles(t *testing.T) {
	pub, key := newKey(t)
	w := newWork(t)
	w.write("releases/a.json", signed(t, key, "1"))
	w.write("releases/x.conf", []byte("not read"))
	w.write("profiles/default.conf", []byte("FLEET_RELEASE = sample/1\nsite = here\n"))
	w.write("fleet.conf", []byte("FLEET_DEFAULT_PROFILE = default\n"))
	w.write("other.conf", []byte("not read"))
	w.commit()
	commit, files, err := w.repo().Files(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("files: %v", len(files))
	}
	s, err := Parse(commit, files, []*mldsa.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	if s.Profiles["default"].Values["site"] != "here" || s.Fleet.DefaultProfile != "default" || s.Fleet.File != "fleet.conf" {
		t.Fatalf("%+v", s)
	}
}

func TestNormalizeValue(t *testing.T) {
	r := testRelease("1")
	r.Variables["start"] = release.Variable{Type: release.TypeExpr}
	r.Variables["on"] = release.Variable{Type: "bool"}
	for _, tc := range []struct{ name, in, want, err string }{
		{"slots", " 2 * 3 ", "6", ""},
		{"slots", "$(HOUR) / 1800", "2", ""},
		{"slots", "x", "", "not an integer"},
		{"on", "TRUE", "true", ""},
		{"on", "yes", "", "not true or false"},
		{"site", "$(MINUTE)", "60", ""},
		{"site", "$(site)", "", "only an expression"},
		{"site", "$(OTHER)", "", "$(OTHER)"},
		{"site", "$ENV(X)", "", "'$'"},
		{"start", "$(START) && (TARGET.WantX =?= true)", "$(start) && (TARGET.WantX =?= true)", ""},
		{"start", "$(start) || $(Start)", "$(start) || $(start)", ""},
		{"start", "$(MINUTE) > 1", "$(MINUTE) > 1", ""},
	} {
		got, err := NormalizeValue(tc.name, r.Variables[tc.name], tc.in)
		if got != tc.want || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s = %q: %q %v", tc.name, tc.in, got, err)
		}
	}
}

// Lending hours that cannot be read are refused, saying what is wrong.
func TestLendingHoursProblems(t *testing.T) {
	empty := ""
	r := &release.Release{Format: release.FormatConf, Variables: map[string]release.Variable{
		"HTC_EP_LENDING_HOURS": {Type: "string", Pattern: "[A-Za-z0-9 :,-]*", Default: &empty},
	}}
	for value, want := range map[string]string{
		"Mon-Fri 18:00-08:00, Sat-Sun": "",
		"":                             "",
		"Mon-Fry":                      `HTC_EP_LENDING_HOURS: "Fry" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun`,
		"Mon 18:00":                    `HTC_EP_LENDING_HOURS: cannot read "Mon 18:00"`,
		"Mon;":                         "does not match",
	} {
		got := ""
		for _, p := range Problems(r, map[string]string{"HTC_EP_LENDING_HOURS": value}) {
			got += p.Error()
		}
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", value, got, want)
		}
	}
	// In a release of format 1, the variable is the release's own.
	r.Format = 1
	if p := Problems(r, map[string]string{"HTC_EP_LENDING_HOURS": "Mon-Fry"}); len(p) != 0 {
		t.Errorf("format 1: %v", p)
	}
}

// FLEET_RELEASE may be a name alone; its version is FLEET_RELEASE_VERSION of
// the profile, which includes the profiles it includes, or else of
// fleet.conf. name/version pins the release whatever the version.
func TestConfReleaseVersion(t *testing.T) {
	pub, key := newKey(t)
	parse := func(files map[string]string) (*Snapshot, error) {
		all := map[string][]byte{"releases/a.json": signed(t, key, "1"), "releases/b.json": signed(t, key, "2")}
		for n, text := range files {
			all[n] = []byte(text)
		}
		return Parse("c", all, []*mldsa.PublicKey{pub})
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  map[string]string // the release of each profile
	}{
		"fleet.conf": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 1\n", "profiles/p.conf": "FLEET_RELEASE = sample\nsite = a\n"},
			map[string]string{"p": "sample/1"}},
		"profile": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 1\n",
			"profiles/p.conf": "FLEET_RELEASE = sample\nfleet_release_version = 2\nsite = a\n",
			"profiles/q.conf": "FLEET_RELEASE = sample\nsite = a\n"},
			map[string]string{"p": "sample/2", "q": "sample/1"}},
		"profile alone": {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample\nFLEET_RELEASE_VERSION = 2\nsite = a\n"},
			map[string]string{"p": "sample/2"}},
		"included": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 1\n",
			"profiles/base.conf": "FLEET_RELEASE = sample\nFLEET_RELEASE_VERSION = 2\nsite = a\n",
			"profiles/p.conf":    "include : base.conf\nsite = b\n"},
			map[string]string{"base": "sample/2", "p": "sample/2"}},
		"included name": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 1\n",
			"profiles/base.conf": "FLEET_RELEASE = sample\nsite = a\n",
			"profiles/p.conf":    "include : base.conf\nFLEET_RELEASE_VERSION = 2\n"},
			map[string]string{"base": "sample/1", "p": "sample/2"}},
		"pinned": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 2\n",
			"profiles/base.conf": "FLEET_RELEASE = sample\nFLEET_RELEASE_VERSION = 2\nsite = a\n",
			"profiles/p.conf":    "include : base.conf\nFLEET_RELEASE = sample/1\n",
			"profiles/q.conf":    "FLEET_RELEASE = sample/1\nsite = a\n",
			// Not a variable of the release, though it is not used.
			"profiles/r.conf": "FLEET_RELEASE = sample/1\nFLEET_RELEASE_VERSION = 2\nsite = a\n"},
			map[string]string{"base": "sample/2", "p": "sample/1", "q": "sample/1", "r": "sample/1"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := parse(tc.files)
			if err != nil {
				t.Fatal(err)
			}
			for n, want := range tc.want {
				if p := s.Profiles[n]; p == nil || p.Release != want || p.Values["site"] == "" {
					t.Errorf("%s: %+v, want release %s", n, p, want)
				}
			}
		})
	}
	for name, tc := range map[string]struct {
		files map[string]string
		file  string
		want  string
	}{
		"no version": {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample\nsite = a\n"}, "profiles/p.conf",
			"FLEET_RELEASE = sample names no version, and neither the profile nor fleet.conf sets FLEET_RELEASE_VERSION"},
		"not in fleet.conf": {map[string]string{"fleet.conf": "FLEET_DEFAULT_PROFILE = q\n", "profiles/p.conf": "FLEET_RELEASE = sample\nsite = a\n",
			"profiles/q.conf": "FLEET_RELEASE = sample/1\nsite = a\n"}, "profiles/p.conf", "names no version"},
		"missing, of fleet.conf": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 3\n", "profiles/p.conf": "FLEET_RELEASE = sample\nsite = a\n"},
			"profiles/p.conf",
			"FLEET_RELEASE = sample, at version 3 (FLEET_RELEASE_VERSION of fleet.conf): release sample/3 is not in this commit"},
		"missing, of the profile": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 1\n",
			"profiles/p.conf": "FLEET_RELEASE = sample\nFLEET_RELEASE_VERSION = 3\nsite = a\n"}, "profiles/p.conf",
			"FLEET_RELEASE = sample, at version 3 (FLEET_RELEASE_VERSION on line 2): release sample/3 is not in this commit"},
		"missing, included": {map[string]string{"profiles/base.conf": "# base\nFLEET_RELEASE_VERSION = 3\n",
			"profiles/p.conf": "include : base.conf\nFLEET_RELEASE = sample\nsite = a\n"}, "profiles/p.conf",
			"(FLEET_RELEASE_VERSION on line 2 of profiles/base.conf): release sample/3 is not in this commit"},
		"profile slash":  {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample\nFLEET_RELEASE_VERSION = sample/1\n"}, "profiles/p.conf", `line 2: FLEET_RELEASE_VERSION: "sample/1" is not a version: it may not hold '/'`},
		"profile space":  {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample\nFLEET_RELEASE_VERSION = 1 2\n"}, "profiles/p.conf", "may not hold spaces"},
		"profile empty":  {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample\nFLEET_RELEASE_VERSION =\n"}, "profiles/p.conf", "the version is empty"},
		"profile refers": {map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample\nFLEET_RELEASE_VERSION = $(MINUTE)\n"}, "profiles/p.conf", "FLEET_RELEASE_VERSION may not refer to anything"},
		"fleet slash": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = sample/1\n", "profiles/p.conf": "FLEET_RELEASE = sample/1\nsite = a\n"},
			"fleet.conf", `FLEET_RELEASE_VERSION: "sample/1" is not a version: it may not hold '/'`},
		"fleet space": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 1 2\n", "profiles/p.conf": "FLEET_RELEASE = sample/1\nsite = a\n"},
			"fleet.conf", "may not hold spaces"},
		"fleet empty": {map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION =\n", "profiles/p.conf": "FLEET_RELEASE = sample/1\nsite = a\n"},
			"fleet.conf", "FLEET_RELEASE_VERSION: the version is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse(tc.files)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.file+": ") {
				t.Fatalf("err = %v, want one of %s with %q", err, tc.file, tc.want)
			}
		})
	}
	// A profile takes the version of a fleet.conf with problems of its own,
	// and has none itself.
	_, err := parse(map[string]string{"fleet.conf": "FLEET_RELEASE_VERSION = 1\nFLEET_UPDATE_OFFRE = false\n",
		"profiles/p.conf": "FLEET_RELEASE = sample\nsite = a\n"})
	if err == nil || !strings.Contains(err.Error(), "FLEET_UPDATE_OFFRE") || strings.Contains(err.Error(), "profiles/p.conf") {
		t.Fatalf("err = %v", err)
	}
}

// FLEET_MINIMUM_VERSION refuses a commit whose profiles name a release below
// it, or one whose version cannot be compared with it.
func TestConfMinimumVersion(t *testing.T) {
	pub, key := newKey(t)
	parse := func(files map[string]string) (*Snapshot, error) {
		all := map[string][]byte{}
		for _, v := range []string{"v1.2.0", "v1.3.0-rc.2", "v1.3.0", "1"} {
			all["releases/"+v+".json"] = signed(t, key, v)
		}
		for n, text := range files {
			all[n] = []byte(text)
		}
		return Parse("c", all, []*mldsa.PublicKey{pub})
	}
	s, err := parse(map[string]string{"fleet.conf": "FLEET_MINIMUM_VERSION = v1.3.0-rc.2\nFLEET_RELEASE_VERSION = v1.3.0\n",
		"profiles/p.conf": "FLEET_RELEASE = sample\nsite = a\n", "profiles/q.conf": "FLEET_RELEASE = sample/v1.3.0-rc.2\nsite = a\n"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Fleet.MinimumVersion != "v1.3.0-rc.2" || s.Profiles["p"].Release != "sample/v1.3.0" {
		t.Errorf("%+v", s.Fleet)
	}
	if s, err := parse(map[string]string{"profiles/p.conf": "FLEET_RELEASE = sample/1\nsite = a\n"}); err != nil || s.Fleet.MinimumVersion != "" {
		t.Errorf("without one: %v", err)
	}
	for name, tc := range map[string]struct {
		files map[string]string
		file  string
		want  string
	}{
		"below": {map[string]string{"fleet.conf": "FLEET_MINIMUM_VERSION = v1.3.0\n", "profiles/p.conf": "FLEET_RELEASE = sample/v1.3.0-rc.2\nsite = a\n"},
			"profiles/p.conf", "release sample/v1.3.0-rc.2: version v1.3.0-rc.2 is below the minimum version v1.3.0 (FLEET_MINIMUM_VERSION of fleet.conf)"},
		"below, by FLEET_RELEASE_VERSION": {map[string]string{"fleet.conf": "FLEET_MINIMUM_VERSION = v1.3.0\nFLEET_RELEASE_VERSION = v1.2.0\n",
			"profiles/p.conf": "FLEET_RELEASE = sample\nsite = a\n"}, "profiles/p.conf", "is below the minimum version v1.3.0"},
		"not comparable": {map[string]string{"fleet.conf": "FLEET_MINIMUM_VERSION = v1.0.0\n", "profiles/p.conf": "FLEET_RELEASE = sample/1\nsite = a\n"},
			"profiles/p.conf", "version 1 cannot be compared with the minimum version v1.0.0"},
		"malformed": {map[string]string{"fleet.conf": "FLEET_MINIMUM_VERSION = 1.3\n", "profiles/p.conf": "FLEET_RELEASE = sample/v1.3.0\nsite = a\n"},
			"fleet.conf", `FLEET_MINIMUM_VERSION: "1.3" is not a version`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse(tc.files)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.file+": ") {
				t.Fatalf("err = %v, want one of %s with %q", err, tc.file, tc.want)
			}
		})
	}
}
