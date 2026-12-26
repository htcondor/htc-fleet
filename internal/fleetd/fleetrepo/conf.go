package fleetrepo

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	condorconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/release"
)

// The repository's files may also be HTCondor configuration: fleet.conf and
// profiles/NAME.conf. They are a narrow part of the language: comments,
// blank lines and NAME = value, one to a line. A value may refer to
// $(MINUTE) and $(HOUR), and an expr variable's value to the variable
// itself, as in START = $(START) && (TARGET.WantX =?= true). A profile may
// begin with lines include : NAME, each naming another profile whose settings
// it takes; its own lines win. Anything else, such as if, an include of a
// file, a continued line or a SUBSYS.NAME, is refused, and so is a name
// given twice in one file.

// Names in a profile that are not the release's variables.
const (
	knobRelease     = "FLEET_RELEASE"
	knobDescription = "FLEET_DESCRIPTION"
	knobOwnerMaySet = "SETTABLE_ATTRS_OWNER"
)

// The settings of fleet.conf.
var (
	knobDefaultProfile = condorconfig.DefineString("FLEET_DEFAULT_PROFILE", "", condorconfig.Startup,
		"The profile of a new machine.")
	knobDefaultProfileWSL = condorconfig.DefineString("FLEET_DEFAULT_PROFILE_WSL", "", condorconfig.Startup,
		"The profile of a new Windows PC.")
	knobDefaultProfileMac = condorconfig.DefineString("FLEET_DEFAULT_PROFILE_MAC", "", condorconfig.Startup,
		"The profile of a new Mac.")
	knobUpdateOffer = condorconfig.DefineBool("FLEET_UPDATE_OFFER", true, condorconfig.Startup,
		"Offer machines newer builds of htc-zygote.")
	knobUpdateProfiles = condorconfig.DefineList("FLEET_UPDATE_PROFILES", nil, condorconfig.Startup,
		"Offer them only to machines with these profiles.")
	knobUpdateSpread = condorconfig.DefineDuration("FLEET_UPDATE_SPREAD", defaultSpread, condorconfig.Startup,
		"How long it takes to offer an update to every machine.")
	knobUpdateStopAfter = condorconfig.DefineInt("FLEET_UPDATE_STOP_AFTER", defaultStopAfter, condorconfig.Startup,
		"How many machines may fail to install an update before it is no longer offered.")
)

var fleetKnobs = []condorconfig.Knob{knobDefaultProfile.Knob, knobDefaultProfileWSL.Knob, knobDefaultProfileMac.Knob, knobUpdateOffer.Knob, knobUpdateProfiles.Knob,
	knobUpdateSpread.Knob, knobUpdateStopAfter.Knob}

// assignment is one line of a file.
type assignment struct {
	Name  string
	Value string // as written, without the spaces around it
	Line  int
	// Self is that the value refers to the name itself.
	Self bool
	// Expanded is the value as HTCondor reads it in its own file, with
	// $(MINUTE) and $(HOUR) replaced.
	Expanded string
	// From is the profile whose file has the line, if it is one that the
	// profile includes.
	From string
}

// where says where the line is.
func (a assignment) where() string {
	if a.From != "" {
		return fmt.Sprintf("line %d of %s%s%s", a.Line, profileDir, a.From, confExt)
	}
	return fmt.Sprintf("line %d", a.Line)
}

// include is a line include : NAME of a profile.
type include struct {
	Name string
	Line int
}

var (
	assignRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)[ \t]*=[ \t]*(.*?)[ \t]*$`)
	refRE    = regexp.MustCompile(`\$\(([A-Za-z_][A-Za-z0-9_]*)\)`)
	// includeRE is include : NAME, with HTCondor's spelling of include.
	includeRE = regexp.MustCompile(`^(?i:include)[ \t]*:[ \t]*(.*)$`)
	// directives are HTCondor's words that a line may start with.
	directives = []string{"include", "if", "elif", "else", "endif", "use", "error", "warning"}
)

// sentinel stands for a variable's earlier value while a file is read. No
// file may hold it: control characters are refused.
const sentinel = "\x01SELF\x01"

// scanConf reads the assignments of a file, refusing what is outside the
// narrow language. With includes, the file is a profile, which may begin with
// lines include : NAME.
func scanConf(data []byte, includes bool) ([]assignment, []include, error) {
	if !utf8.Valid(data) {
		return nil, nil, errors.New("the file is not UTF-8")
	}
	var out []assignment
	var incs []include
	var errs []error
	seen := map[string]int{}
	for i, line := range strings.Split(string(data), "\n") {
		n := i + 1
		bad := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("line %d: %s", n, fmt.Sprintf(format, args...)))
		}
		if strings.ContainsFunc(line, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
			bad("control characters, such as a carriage return, are not allowed")
			continue
		}
		text := strings.TrimSpace(line)
		switch {
		case strings.HasSuffix(text, `\`):
			bad(`a line may not end in \, which would continue it`)
			continue
		case text == "" || strings.HasPrefix(text, "#"):
			continue
		}
		if m := includeRE.FindStringSubmatch(text); includes && m != nil {
			switch name := m[1]; {
			case strings.HasSuffix(name, confExt) && profileRE.MatchString(strings.TrimSuffix(name, confExt)):
				bad("include names a profile, not its file: include : %s", strings.TrimSuffix(name, confExt))
			case !profileRE.MatchString(name):
				bad("want include : NAME, the name of another profile, such as include : default")
			case len(out) > 0:
				bad("include must come before the profile's own settings")
			case slices.ContainsFunc(incs, func(i include) bool { return i.Name == name }):
				bad("%s is included twice", name)
			default:
				incs = append(incs, include{Name: name, Line: n})
			}
			continue
		}
		m := assignRE.FindStringSubmatch(text)
		if m == nil {
			words := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == '\t' || r == ':' || r == '=' })
			if len(words) > 0 && slices.Contains(directives, strings.ToLower(words[0])) {
				word := strings.ToLower(words[0])
				bad("%s is not allowed here; only NAME = value", word)
			} else {
				bad("want NAME = value, with a name of letters, digits and '_'")
			}
			continue
		}
		a := assignment{Name: m[1], Value: m[2], Line: n}
		if slices.Contains(directives, strings.ToLower(a.Name)) {
			bad("%s is HTCondor's word, not a name", a.Name)
			continue
		}
		if first, ok := seen[strings.ToUpper(a.Name)]; ok {
			bad("%s is also set on line %d; set each name once", a.Name, first)
			continue
		}
		seen[strings.ToUpper(a.Name)] = n
		if err := checkRefs(&a); err != nil {
			bad("%s: %v", a.Name, err)
			continue
		}
		out = append(out, a)
	}
	return out, incs, errors.Join(errs...)
}

// withoutIncludes is the file with its include lines blank, so that HTCondor
// reads the rest with the same line numbers.
func withoutIncludes(data []byte, incs []include) []byte {
	if len(incs) == 0 {
		return data
	}
	lines := strings.Split(string(data), "\n")
	for _, i := range incs {
		lines[i.Line-1] = ""
	}
	return []byte(strings.Join(lines, "\n"))
}

// checkRefs allows $(MINUTE), $(HOUR) and the name itself, and no other '$'.
// A reference to the name itself is written $(NAME) after, in the name's
// spelling.
func checkRefs(a *assignment) error {
	var bad error
	rest := refRE.ReplaceAllStringFunc(a.Value, func(m string) string {
		ref := m[2 : len(m)-1]
		switch {
		case strings.EqualFold(ref, "MINUTE") || strings.EqualFold(ref, "HOUR"):
		case strings.EqualFold(ref, a.Name):
			a.Self = true
		default:
			bad = fmt.Errorf("$(%s): a value may refer only to $(MINUTE), $(HOUR) and, for an expression, to %s itself", ref, a.Name)
		}
		return ""
	})
	if bad != nil {
		return bad
	}
	if strings.Contains(rest, "$") {
		return errors.New("'$' is allowed only in $(MINUTE), $(HOUR) and, for an expression, $(" + a.Name + ")")
	}
	if a.Self {
		a.Value = refRE.ReplaceAllStringFunc(a.Value, func(m string) string {
			if strings.EqualFold(m[2:len(m)-1], a.Name) {
				return "$(" + a.Name + ")"
			}
			return m
		})
	}
	return nil
}

// readConf reads a file as HTCondor does, with no access to anything but its
// text and the time constants, and checks that HTCondor reads each line as
// scanConf did. A name that refers to itself has the sentinel for its
// earlier value.
func readConf(name string, data []byte, lines []assignment) (*condorconfig.Config, error) {
	cc := condorconfig.NewEmptyWithOptions(condorconfig.ConfigOptions{SkipDefaults: true, TimeConstants: true,
		NoEnvOverrides: true, NoLocalAccess: true, HTCondorCompat: true})
	for _, a := range lines {
		if a.Self {
			cc.Set(a.Name, sentinel)
		}
	}
	if err := cc.ReadSource(name, strings.NewReader(string(data))); err != nil {
		return nil, err
	}
	assigned := cc.AssignedNames()
	var errs []error
	for i := range lines {
		a := &lines[i]
		a.Expanded, _ = cc.Get(a.Name)
		raw, ok := cc.RawValue(a.Name)
		if !ok || strings.ReplaceAll(raw, sentinel, "$("+a.Name+")") != a.Value {
			errs = append(errs, fmt.Errorf("line %d: HTCondor reads %s as %q", a.Line, a.Name, raw))
		}
		delete(assigned, strings.ToUpper(a.Name))
	}
	for _, n := range slices.Sorted(maps.Keys(assigned)) {
		errs = append(errs, fmt.Errorf("HTCondor reads an assignment of %s that is not a line of its own", assigned[n]))
	}
	return cc, errors.Join(errs...)
}

// confProfile is a profiles/NAME.conf file read on its own.
type confProfile struct {
	includes []include
	lines    []assignment
	err      error
}

// readConfProfile reads a profile's file without the profiles it includes.
func readConfProfile(data []byte) *confProfile {
	lines, incs, err := scanConf(data, true)
	if err != nil {
		return &confProfile{err: err}
	}
	if _, err := readConf("profile", withoutIncludes(data, incs), lines); err != nil {
		return &confProfile{err: err}
	}
	var errs []error
	for _, a := range lines {
		switch strings.ToUpper(a.Name) {
		case knobRelease, knobDescription, knobOwnerMaySet:
			if a.Self || strings.Contains(a.Value, "$") {
				errs = append(errs, fmt.Errorf("line %d: %s may not refer to anything", a.Line, a.Name))
			}
		}
	}
	return &confProfile{includes: incs, lines: lines, err: errors.Join(errs...)}
}

// Limits on includes: how deep they go, and how long a value may grow as
// values that refer to themselves build on others. A longer value would be
// refused anyway, as more than HTCondor reads from a profile's layer.
const (
	maxIncludeDepth = 8
	maxConfValue    = 64 << 10
)

// flattenConf is the lines of profile name as HTCondor reads an include: those
// of each profile it includes, in order, where its include line is, then its
// own. stack is the profiles that include it, and seen every profile reached
// so far: a profile reached twice, by a cycle or by two paths, is refused.
func flattenConf(name string, confs map[string]*confProfile, stack []string, seen map[string]string) ([]assignment, error) {
	c := confs[name]
	from := ""
	if len(stack) > 0 {
		from = name
	}
	var out []assignment
	var errs []error
	stack = append(stack, name)
	for _, inc := range c.includes {
		where := assignment{Line: inc.Line, From: from}.where()
		bad := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("%s: %s", where, fmt.Sprintf(format, args...)))
		}
		switch other, twice := seen[inc.Name]; {
		case slices.Contains(stack, inc.Name):
			bad("profiles include each other: %s, %s", strings.Join(stack, ", "), inc.Name)
			continue
		case twice:
			bad("%s is included twice, also by %s; include it once", inc.Name, other)
			continue
		case confs[inc.Name] == nil:
			bad("there is no profile %s in HTCondor configuration (%s%s%s)", inc.Name, profileDir, inc.Name, confExt)
			continue
		case confs[inc.Name].err != nil:
			bad("include : %s: profile %s has problems of its own", inc.Name, inc.Name)
			continue
		case len(stack) > maxIncludeDepth:
			bad("includes go more than %d deep", maxIncludeDepth)
			continue
		}
		seen[inc.Name] = name
		lines, err := flattenConf(inc.Name, confs, stack, seen)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, lines...)
	}
	for _, a := range c.lines {
		a.From = from
		out = append(out, a)
	}
	return out, errors.Join(errs...)
}

// resolveConf is the settings of profile name with the profiles it includes:
// each line in HTCondor's order replaces an earlier value of its name, and a
// value that refers to itself refers, in parentheses, to the value before it,
// or with none to the release's.
func resolveConf(name string, confs map[string]*confProfile) ([]assignment, error) {
	if err := confs[name].err; err != nil {
		return nil, err
	}
	lines, err := flattenConf(name, confs, nil, map[string]string{})
	if err != nil {
		return nil, err
	}
	var out []assignment
	index := map[string]int{}
	for _, a := range lines {
		key := strings.ToUpper(a.Name)
		i, ok := index[key]
		if !ok {
			index[key] = len(out)
			out = append(out, a)
			continue
		}
		if a.Self {
			a.Value = strings.ReplaceAll(a.Value, "$("+a.Name+")", "("+out[i].Value+")")
			if len(a.Value) > maxConfValue {
				return nil, fmt.Errorf("%s: %s comes to more than %d bytes", a.where(), a.Name, maxConfValue)
			}
		}
		out[i] = a
	}
	return out, nil
}

// parseConfProfile reads profiles/NAME.conf, with the profiles it includes.
func parseConfProfile(name string, confs map[string]*confProfile, releases map[string]*Release) (*Profile, *Release, error) {
	lines, err := resolveConf(name, confs)
	if err != nil {
		return nil, nil, err
	}
	p := &Profile{}
	var errs []error
	var owner string
	var vars []assignment
	for _, a := range lines {
		switch strings.ToUpper(a.Name) {
		case knobRelease:
			p.Release = a.Value
		case knobDescription:
			p.Description = a.Value
		case knobOwnerMaySet:
			owner = a.Value
		default:
			vars = append(vars, a)
		}
	}
	if p.Release == "" {
		return nil, nil, errors.Join(append(errs, errors.New(knobRelease+" is required: the release, as name/version"))...)
	}
	r := releases[p.Release]
	if r == nil {
		return nil, nil, errors.Join(append(errs, fmt.Errorf("%s: release %q is not in this commit", knobRelease, p.Release))...)
	}
	for _, a := range vars {
		name, v, ok := r.Lookup(a.Name)
		if !ok {
			errs = append(errs, fmt.Errorf("%s: release %s does not declare %s", a.where(), p.Release, a.Name))
			continue
		}
		value, err := confValue(a, v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", a.where(), a.Name, err))
			continue
		}
		if p.Values == nil {
			p.Values = map[string]string{}
		}
		p.Values[name] = value
	}
	if owner != "" {
		names, err := settable(r.Release, owner)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", knobOwnerMaySet, err))
		}
		p.OwnerMaySet = names
	}
	return p, r, errors.Join(errs...)
}

// confValue is a variable's value as it is sent: an int evaluated, as
// HTCondor's param_integer does, and a bool as true or false.
func confValue(a assignment, v release.Variable) (string, error) {
	if a.Self && v.Type != release.TypeExpr {
		return "", errors.New("only an expression may refer to itself")
	}
	return Normalize(v, a.Expanded, a.Value)
}

// Normalize is a variable's value, written in HTCondor's syntax, as it is
// sent to machines: an int is evaluated (2 * 60, or 2 * $(MINUTE) as
// written, is 120), a bool is true or false in any case, and an expression
// is kept as written. expanded is the value with $(MINUTE) and $(HOUR)
// replaced; written is the value as written.
func Normalize(v release.Variable, expanded, written string) (string, error) {
	switch v.Type {
	case "int":
		n, err := condorconfig.ParseInteger(expanded)
		if err != nil {
			return "", fmt.Errorf("%q is not an integer", written)
		}
		return strconv.FormatInt(n, 10), nil
	case "bool":
		switch strings.ToLower(expanded) {
		case "true", "false":
			return strings.ToLower(expanded), nil
		}
		return "", fmt.Errorf("%q is not true or false", written)
	case release.TypeExpr:
		return written, nil
	}
	return expanded, nil
}

// NormalizeValue is Normalize for a value typed in by a person: $(MINUTE) and
// $(HOUR) are expanded, and, for an expression, $(NAME) of the variable
// itself is kept. Anything else that refers to a macro is refused.
func NormalizeValue(name string, v release.Variable, value string) (string, error) {
	value = strings.TrimSpace(value)
	a := assignment{Name: name, Value: value}
	if err := checkRefs(&a); err != nil {
		return "", err
	}
	if a.Self && v.Type != release.TypeExpr {
		return "", errors.New("only an expression may refer to itself")
	}
	expanded := refRE.ReplaceAllStringFunc(value, func(m string) string {
		switch strings.ToUpper(m[2 : len(m)-1]) {
		case "MINUTE":
			return "60"
		case "HOUR":
			return "3600"
		}
		return m
	})
	return Normalize(v, expanded, a.Value)
}

// settable reads SETTABLE_ATTRS_OWNER: names or patterns with '*', separated
// by commas or spaces, as HTCondor's SETTABLE_ATTRS lists are. Each must match
// a variable of r, and the result is those variables.
func settable(r *release.Release, list string) ([]string, error) {
	var out []string
	var errs []error
	for _, pattern := range condorconfig.SplitConfigList(list) {
		var matched []string
		for _, name := range slices.Sorted(maps.Keys(r.Variables)) {
			if ok, _ := path.Match(strings.ToUpper(pattern), strings.ToUpper(name)); ok && strings.ContainsAny(pattern, "*") ||
				strings.EqualFold(pattern, name) {
				matched = append(matched, name)
			}
		}
		if strings.ContainsAny(pattern, "?[]\\") || len(matched) == 0 {
			errs = append(errs, fmt.Errorf("%q matches no variable of release %s %s", pattern, r.Name, r.Version))
			continue
		}
		for _, m := range matched {
			if !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	return out, errors.Join(errs...)
}

// parseConfFleet reads fleet.conf.
func parseConfFleet(data []byte) (Fleet, error) {
	f := defaultFleet()
	lines, _, err := scanConf(data, false)
	if err != nil {
		return f, err
	}
	cc, err := readConf("fleet.conf", data, lines)
	if err != nil {
		return f, err
	}
	var errs []error
	for _, a := range lines {
		if !slices.ContainsFunc(fleetKnobs, func(k condorconfig.Knob) bool { return strings.EqualFold(k.Name(), a.Name) }) {
			errs = append(errs, fmt.Errorf("line %d: %s is not a setting of fleet.conf", a.Line, a.Name))
		}
	}
	cc.SetKnobErrorHandler(func(k condorconfig.Knob, raw string, err error) {
		errs = append(errs, fmt.Errorf("%s = %s: %w", k.Name(), raw, err))
	})
	f.DefaultProfile, f.DefaultProfileWSL = knobDefaultProfile.Get(cc), knobDefaultProfileWSL.Get(cc)
	f.DefaultProfileMac = knobDefaultProfileMac.Get(cc)
	f.Updates.Offer = knobUpdateOffer.Get(cc)
	if v, ok := knobUpdateProfiles.Lookup(cc); ok {
		f.Updates.OnlyProfiles = v
	}
	if slices.ContainsFunc(lines, func(a assignment) bool {
		return strings.EqualFold(a.Name, knobUpdateProfiles.Name()) && len(condorconfig.SplitConfigList(a.Value)) == 0
	}) {
		// HTCondor reads an empty list as no setting; here it is refused,
		// as it could mean no machine.
		f.Updates.OnlyProfiles = []string{}
	}
	if raw, ok := cc.Get(knobUpdateSpread.Name()); ok {
		d, err := config.ParseDuration(strings.TrimSpace(raw))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s = %s: %w", knobUpdateSpread.Name(), raw, err))
		}
		f.Updates.Spread = config.Duration(d)
	}
	n := knobUpdateStopAfter.Get(cc)
	if n < -1<<31 || n > 1<<31-1 {
		errs = append(errs, fmt.Errorf("%s is too large", knobUpdateStopAfter.Name()))
	} else {
		f.Updates.StopAfter = int(n)
	}
	f.conf = true
	return f, errors.Join(errs...)
}
