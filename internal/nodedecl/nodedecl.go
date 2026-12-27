// Package nodedecl reads node declarations: the `.node.hcl` files under a
// workspace's .cog/config/node/nodes/ that say what a node is meant to be
// (`node "<name>" { environment "<env>" { kernel "<k>" {...} stage_ui "<s>" {...} } }`).
//
// It is a general reader, not a Stage one. It parses a file into a tree of
// blocks that any consumer can walk (Node, Blocks, Find), and it decodes one
// block into a consumer's own Go struct with Block.Decode, which is strict:
//
//   - an attribute or block the target struct does not name is an error
//     (gohcl's own schema check; a consumer opts into a catch-all only by
//     declaring an `hcl:",remain"` field itself);
//   - a value whose HCL type is not exactly the Go field's type is an error
//     (a number where a string is declared, a null, a list holding a number),
//     instead of gohcl's usual silent conversion;
//   - only literal values are accepted: there are no variables or functions,
//     so an expression that needs one is an error, not an empty value.
//
// Nothing here knows about any particular block type. Today the Stage UI
// renderer (internal/engine/stage_ui_render.go) is the only consumer; a
// later read-declaration verb is meant to sit on the same reader.
package nodedecl

import (
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// File is one parsed declaration file.
type File struct {
	Path string
	body *hclsyntax.Body
}

// Block is one block in a declaration: its type, labels and body.
type Block struct {
	Type   string
	Labels []string
	Range  hcl.Range
	body   *hclsyntax.Body
}

// Load reads and parses a declaration file.
func Load(path string) (*File, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(src, path)
}

// Parse parses declaration source. The filename is used only in messages.
func Parse(src []byte, filename string) (*File, error) {
	f, diags := hclsyntax.ParseConfig(src, filename, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return nil, fmt.Errorf("parse %s: %s", filename, diags.Error())
	}
	body, ok := f.Body.(*hclsyntax.Body)
	if !ok {
		return nil, fmt.Errorf("parse %s: not native HCL syntax", filename)
	}
	return &File{Path: filename, body: body}, nil
}

// Root is the file's top level as a block with no type or labels.
func (f *File) Root() *Block { return &Block{body: f.body, Range: f.body.SrcRange} }

// Node returns the one `node "<name>"` block. It is an error when the file
// declares that node more than once or not at all.
func (f *File) Node(name string) (*Block, error) {
	var found []*Block
	for _, b := range f.Root().Blocks("node") {
		if len(b.Labels) == 1 && b.Labels[0] == name {
			found = append(found, b)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%s: no node %q block", f.Path, name)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("%s: node %q is declared %d times (%s)", f.Path, name, len(found), ranges(found))
}

// Blocks returns the direct child blocks of type typ, in source order.
func (b *Block) Blocks(typ string) []*Block {
	var out []*Block
	for _, c := range b.body.Blocks {
		if c.Type == typ {
			out = append(out, wrap(c))
		}
	}
	return out
}

// Find returns every block of type typ anywhere under b (depth-first, source
// order), not counting b itself. A block found is not searched further, so a
// typ block nested inside another typ block is not returned twice.
func (b *Block) Find(typ string) []*Block {
	var out []*Block
	var walk func(body *hclsyntax.Body)
	walk = func(body *hclsyntax.Body) {
		for _, c := range body.Blocks {
			if c.Type == typ {
				out = append(out, wrap(c))
				continue
			}
			walk(c.Body)
		}
	}
	walk(b.body)
	return out
}

// HasAttr reports whether the block's body sets attribute name. It tells an
// attribute written as an empty value (`x = []`) from one not written at all,
// which a decoded Go zero value cannot.
func (b *Block) HasAttr(name string) bool {
	_, ok := b.body.Attributes[name]
	return ok
}

// AttrNames returns the names of the attributes the block sets.
func (b *Block) AttrNames() []string {
	out := make([]string, 0, len(b.body.Attributes))
	for n := range b.body.Attributes {
		out = append(out, n)
	}
	return out
}

// Attr evaluates attribute name as a literal value. ok=false when unset.
func (b *Block) Attr(name string) (v cty.Value, ok bool, err error) {
	a, ok := b.body.Attributes[name]
	if !ok {
		return cty.NilVal, false, nil
	}
	v, diags := a.Expr.Value(nil)
	if diags.HasErrors() {
		return cty.NilVal, true, fmt.Errorf("%s: %s", a.SrcRange, diags.Error())
	}
	return v, true, nil
}

// Decode decodes the block's body into target (a pointer to a struct with
// gohcl `hcl:"..."` tags), strictly: see the package doc. Labels are not part
// of the body; read them from b.Labels.
func (b *Block) Decode(target any) error {
	rv := reflect.ValueOf(target)
	if rv.Kind() != reflect.Pointer || rv.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("nodedecl: Decode wants a pointer to a struct, got %T", target)
	}
	where := b.Type
	if len(b.Labels) > 0 {
		where += ` "` + strings.Join(b.Labels, `" "`) + `"`
	}
	if err := checkExactTypes(b.body, rv.Elem().Type(), where); err != nil {
		return err
	}
	if diags := gohcl.DecodeBody(b.body, nil, target); diags.HasErrors() {
		return fmt.Errorf("%s: %s", where, diags.Error())
	}
	return nil
}

func wrap(c *hclsyntax.Block) *Block {
	return &Block{Type: c.Type, Labels: append([]string(nil), c.Labels...), Range: c.Range(), body: c.Body}
}

func ranges(bs []*Block) string {
	var s []string
	for _, b := range bs {
		s = append(s, b.Range.String())
	}
	return strings.Join(s, ", ")
}

var hclBodyType = reflect.TypeOf((*hcl.Body)(nil)).Elem()

// checkExactTypes walks the struct's hcl tags against the body and refuses a
// value gohcl would convert: gohcl turns 7873 into "7873" for a string field
// and a null into "", and the reader must never hand a consumer a value the
// file did not literally say. Unknown names are left to gohcl, which already
// reports them ("Unsupported argument" / "Unsupported block type").
func checkExactTypes(body *hclsyntax.Body, t reflect.Type, where string) error {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("hcl")
		if tag == "" {
			continue
		}
		name, kind, _ := strings.Cut(tag, ",")
		switch kind {
		case "label", "remain":
			continue
		case "block":
			et := f.Type
			for et.Kind() == reflect.Pointer || et.Kind() == reflect.Slice {
				et = et.Elem()
			}
			if et.Kind() != reflect.Struct {
				continue
			}
			for _, c := range body.Blocks {
				if c.Type == name {
					w := where + " > " + c.Type
					if len(c.Labels) > 0 {
						w += ` "` + strings.Join(c.Labels, `" "`) + `"`
					}
					if err := checkExactTypes(c.Body, et, w); err != nil {
						return err
					}
				}
			}
			continue
		}
		// attr, optional, or no kind (an attribute).
		a, ok := body.Attributes[name]
		if !ok {
			continue
		}
		if f.Type == hclBodyType || f.Type == reflect.TypeOf((*hcl.Expression)(nil)).Elem() {
			continue
		}
		v, diags := a.Expr.Value(nil)
		if diags.HasErrors() {
			return fmt.Errorf("%s: %s: only literal values are allowed: %s", where, name, diags.Error())
		}
		if err := exactType(v, f.Type); err != nil {
			return fmt.Errorf("%s: %s (%s): %w", where, name, a.SrcRange, err)
		}
	}
	return nil
}

func exactType(v cty.Value, t reflect.Type) error {
	if v.IsNull() {
		return fmt.Errorf("null is not a value")
	}
	if !v.IsWhollyKnown() {
		return fmt.Errorf("value is not known")
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	vt := v.Type()
	switch t.Kind() {
	case reflect.String:
		if vt != cty.String {
			return fmt.Errorf("want a string, got %s", vt.FriendlyName())
		}
	case reflect.Bool:
		if vt != cty.Bool {
			return fmt.Errorf("want a bool, got %s", vt.FriendlyName())
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		if vt != cty.Number {
			return fmt.Errorf("want a number, got %s", vt.FriendlyName())
		}
	case reflect.Slice:
		if !(vt.IsTupleType() || vt.IsListType() || vt.IsSetType()) {
			return fmt.Errorf("want a list, got %s", vt.FriendlyName())
		}
		i := 0
		for it := v.ElementIterator(); it.Next(); i++ {
			_, ev := it.Element()
			if err := exactType(ev, t.Elem()); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
	}
	// Other Go types (maps, cty.Value, structs) are left to gohcl's decode.
	return nil
}
