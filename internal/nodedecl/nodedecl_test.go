package nodedecl

import (
	"strings"
	"testing"
)

const sample = `
node "n1" {
  hostname = "H"
  environment "wsl" {
    kernel "wsl" {
      port = 6932
    }
    stage_ui "wsl" {
      addr  = "127.0.0.1:7873"
      owned = []
      inner {
        x = "y"
      }
    }
  }
  environment "windows" {
    kernel "windows" { port = 6931 }
  }
}
`

type inner struct {
	X string `hcl:"x"`
}

type target struct {
	Addr  string   `hcl:"addr,optional"`
	Owned []string `hcl:"owned,optional"`
	Inner *inner   `hcl:"inner,block"`
}

func mustParse(t *testing.T, src string) *File {
	t.Helper()
	f, err := Parse([]byte(src), "t.hcl")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestWalkIsGeneral(t *testing.T) {
	f := mustParse(t, sample)
	n, err := f.Node("n1")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(n.Blocks("environment")); got != 2 {
		t.Fatalf("environments = %d", got)
	}
	ks := n.Find("kernel")
	if len(ks) != 2 || ks[0].Labels[0] != "wsl" || ks[1].Labels[0] != "windows" {
		t.Fatalf("kernels = %+v", ks)
	}
	if v, ok, err := ks[0].Attr("port"); err != nil || !ok || v.AsBigFloat().String() != "6932" {
		t.Fatalf("port = %v %v %v", v, ok, err)
	}
	if _, err := f.Node("nope"); err == nil {
		t.Fatal("missing node accepted")
	}
}

func TestDuplicateNodeRefused(t *testing.T) {
	f := mustParse(t, `node "a" {}
node "a" {}`)
	if _, err := f.Node("a"); err == nil || !strings.Contains(err.Error(), "2 times") {
		t.Fatalf("err = %v", err)
	}
}

func TestDecodeStrict(t *testing.T) {
	f := mustParse(t, sample)
	n, _ := f.Node("n1")
	s := n.Find("stage_ui")[0]
	var got target
	if err := s.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Addr != "127.0.0.1:7873" || got.Owned == nil || len(got.Owned) != 0 || got.Inner == nil || got.Inner.X != "y" {
		t.Fatalf("got %+v", got)
	}
	if !s.HasAttr("owned") || s.HasAttr("addr2") {
		t.Fatal("HasAttr")
	}
}

func TestDecodeRefuses(t *testing.T) {
	cases := map[string]string{
		"unknown attr":    `addr = "a"` + "\n" + `bogus = "b"`,
		"unknown block":   `addr = "a"` + "\n" + `bogus {}`,
		"number for str":  `addr = 7873`,
		"bool for str":    `addr = true`,
		"null":            `addr = null`,
		"num in list":     `owned = ["/a", 2]`,
		"string for list": `owned = "/a"`,
		"variable":        `addr = var.x`,
		"function":        `addr = upper("a")`,
		"interpolation":   `addr = "${var.x}"`,
		"nested unknown":  "inner {\n x = \"y\"\n z = \"w\"\n}",
		"nested type":     "inner {\n x = 1\n}",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			f := mustParse(t, "b {\n"+body+"\n}")
			var got target
			if err := f.Root().Blocks("b")[0].Decode(&got); err == nil {
				t.Fatalf("accepted: %+v", got)
			}
		})
	}
}

func TestParseError(t *testing.T) {
	if _, err := Parse([]byte(`node "a" {`), "x.hcl"); err == nil {
		t.Fatal("unterminated block accepted")
	}
}
