package console

import (
	"bytes"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

// The script of the console is written as ECMAScript modules, one per file, in
// a plain style: an import names what it takes from a module next to it, and
// export stands in front of a function, a class or a const.
var (
	importOf  = regexp.MustCompile(`(?m)^import (\{[^}]*\}) from '\./([a-z-]+\.js)';$`)
	exportOf  = regexp.MustCompile(`(?m)^export ((?:async function|function|const|class) (\w+))`)
	otherwise = regexp.MustCompile(`(?m)^(?:import|export)\b.*`)
)

// joinModules makes one script of the module entry and everything it imports.
//
// A page then never runs the parts of two builds. With a file for each module
// it could: while the nodes of a cluster are replaced by another build, the old
// and the new servers answer behind one load balancer, each with the files it has.
//
// Every module becomes a function that runs once and returns what the module
// exports, behind the functions of the modules it imports. Its other names stay
// its own. What departs from the style above is an error, and so is a name that
// is imported and not there, which a browser would only find when the line runs.
func joinModules(files fs.FS, entry string) ([]byte, error) {
	j := joiner{files: files, exports: map[string][]string{}}
	j.script.WriteString("const $modules = {};\n")
	if err := j.add(entry); err != nil {
		return nil, err
	}
	return j.script.Bytes(), nil
}

type joiner struct {
	files  fs.FS
	script bytes.Buffer
	// exports has what each module offers, nil while its imports are being
	// added.
	exports map[string][]string
}

func (j *joiner) add(module string) error {
	if offers, seen := j.exports[module]; seen {
		if offers == nil {
			return fmt.Errorf("%s imports itself, directly or through another module", module)
		}
		return nil
	}
	j.exports[module] = nil
	source, err := fs.ReadFile(j.files, module)
	if err != nil {
		return err
	}
	for _, match := range importOf.FindAllSubmatch(source, -1) {
		if err := j.imports(module, string(match[2]), string(match[1])); err != nil {
			return err
		}
	}
	offers := []string{}
	for _, match := range exportOf.FindAllSubmatch(source, -1) {
		offers = append(offers, string(match[2]))
	}
	source = importOf.ReplaceAll(source, []byte("const $1 = $$modules['$2'];"))
	source = exportOf.ReplaceAll(source, []byte("$1"))
	if odd := otherwise.Find(source); odd != nil {
		return fmt.Errorf("%s: %q is an import or an export in a style that is not joined", module, odd)
	}
	j.exports[module] = offers
	fmt.Fprintf(&j.script, "\n$modules['%s'] = (() => {\n%s\nreturn { %s };\n})();\n",
		module, bytes.TrimSpace(source), strings.Join(offers, ", "))
	return nil
}

// imports adds the module from and checks that it offers the names.
func (j *joiner) imports(module, from, names string) error {
	if err := j.add(from); err != nil {
		return err
	}
	offered := map[string]bool{}
	for _, name := range j.exports[from] {
		offered[name] = true
	}
	for name := range strings.SplitSeq(strings.Trim(names, "{}"), ",") {
		if name = strings.TrimSpace(name); name != "" && !offered[name] {
			return fmt.Errorf("%s imports %s, which %s does not export", module, name, from)
		}
	}
	return nil
}
