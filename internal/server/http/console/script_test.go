package console

import (
	"strings"
	"testing"
	"testing/fstest"
)

func modules(files map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for name, content := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(content)}
	}
	return fsys
}

func TestJoinModules(t *testing.T) {
	t.Parallel()
	got, err := joinModules(modules(map[string]string{
		"main.js": "import { a } from './a.js';\nimport {\n  b,\n  Late,\n} from './b.js';\n\n// The word import at the start of a line of text is fine:\n//   import nothing\nstart(a, b, Late);\n",
		"b.js":    "import { a } from './a.js';\nconst private = a;\nexport async function b() {}\nexport class Late {}\n",
		"a.js":    "// A comment.\nexport const a = 1;\nfunction hidden() {}\n",
	}), "main.js")
	if err != nil {
		t.Fatal(err)
	}
	want := `const $modules = {};

$modules['a.js'] = (() => {
// A comment.
const a = 1;
function hidden() {}
return { a };
})();

$modules['b.js'] = (() => {
const { a } = $modules['a.js'];
const private = a;
async function b() {}
class Late {}
return { b, Late };
})();

$modules['main.js'] = (() => {
const { a } = $modules['a.js'];
const {
  b,
  Late,
} = $modules['b.js'];

// The word import at the start of a line of text is fine:
//   import nothing
start(a, b, Late);
return {  };
})();
`
	if string(got) != want {
		t.Errorf("joined:\n%s\nwant:\n%s", got, want)
	}
}

func TestJoinModulesRefusesWhatItCannotJoin(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		files map[string]string
		want  string
	}{
		"a module that is missing": {
			map[string]string{"main.js": "import { a } from './a.js';\n"}, "a.js",
		},
		"a name that is not exported": {
			map[string]string{"main.js": "import { a, b } from './a.js';\n", "a.js": "export const a = 1;\nconst b = 2;\n"},
			"main.js imports b, which a.js does not export",
		},
		"modules that import each other": {
			map[string]string{
				"main.js": "import { a } from './a.js';\n", "a.js": "import { b } from './b.js';\nexport const a = 1;\n",
				"b.js": "import { a } from './a.js';\nexport const b = 1;\n",
			},
			"a.js imports itself, directly or through another module",
		},
		"another name for an import": {
			map[string]string{"main.js": "import { a as b } from './a.js';\n", "a.js": "export const a = 1;\n"}, "main.js imports a as b",
		},
		"a default import":   {map[string]string{"main.js": "import a from './a.js';\n"}, "in a style that is not joined"},
		"a default export":   {map[string]string{"main.js": "export default 1;\n"}, "in a style that is not joined"},
		"a list of exports":  {map[string]string{"main.js": "const a = 1;\nexport { a };\n"}, "in a style that is not joined"},
		"a changing export":  {map[string]string{"main.js": "export let a = 1;\n"}, "in a style that is not joined"},
		"another origin":     {map[string]string{"main.js": "import { a } from 'https://example.com/a.js';\n"}, "in a style that is not joined"},
		"an import for show": {map[string]string{"main.js": "import './a.js';\n"}, "in a style that is not joined"},
	} {
		if script, err := joinModules(modules(tt.files), "main.js"); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want an error with %q; joined:\n%s", name, err, tt.want, script)
		}
	}
}
