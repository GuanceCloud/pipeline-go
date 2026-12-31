package funcs

import (
	"bytes"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"text/template"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

type DocVarb struct {
	Name   string
	FnDesc *runtimev2.FnDesc
	FnExp  *FuncExample
}

// docs 类型定义
type docs []*DocVarb

// 实现 sort.Interface 接口的 Len 方法
func (d docs) Len() int {
	return len(d)
}

// 实现 sort.Interface 接口的 Less 方法
func (d docs) Less(i, j int) bool {
	return d[i].Name < d[j].Name
}

// 实现 sort.Interface 接口的 Swap 方法
func (d docs) Swap(i, j int) {
	d[i], d[j] = d[j], d[i]
}

func GenDocs(e map[string]*FuncExample, f map[string]*runtimev2.Fn) []*DocVarb {
	var r []*DocVarb
	for name, fnD := range f {
		d := DocVarb{
			Name:   name,
			FnDesc: &fnD.Desc,
		}
		if v, ok := e[name]; ok {
			d.FnExp = v
		}

		r = append(r, &d)
	}
	sort.Sort(docs(r))
	return r
}

func indentLines(text string) string {
	var result bytes.Buffer
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		result.WriteString("    ")
		result.WriteString(line)
		if i < len(lines)-1 {
			result.WriteString("\n")
		}
	}

	return result.String()
}

// GenerateDocs used to generate function docs, lang is zh or en
func GenerateDocs(lang string) (string, error) {
	var r string
	var tmplLang string
	switch lang {
	case "zh", "zh-cn":
		tmplLang = "./docs/function_doc.zh.tmpl"
	default:
		tmplLang = "./docs/function_doc.tmpl"
	}

	docBuf, err := os.ReadFile(tmplLang)
	if err != nil {
		return "", err
	}

	temp := template.New("docs")
	temp = temp.Funcs(template.FuncMap{
		"signature": func(d *runtimev2.FnDesc) string {
			return d.Signature()
		},
		"typestr": func(p *runtimev2.Param) string {
			return p.TypStr()
		},
		"trigger_output": func(d []trigger.Data) string {
			b := bytes.NewBuffer([]byte{})
			enc := json.NewEncoder(b)
			enc.SetIndent("", "    ")
			_ = enc.Encode(d)
			return indentLines(b.String())
		},
		"indentLines": indentLines,
	})

	if temp, err = temp.Parse(string(docBuf)); err != nil {
		return "", err
	}

	b := bytes.NewBuffer([]byte{})
	err = temp.Execute(b, GenDocs(FnExps, Funcs))
	if err != nil {
		return "", err
	}
	r = b.String()
	return r, nil
}

type FuncElem struct {
	Name      string           `json:"name"`
	Signature string           `json:"signature"`
	Desc      string           `json:"desc"`
	Params    []*FuncElemParam `json:"params"`
	Returns   []*FuncElemRet   `json:"returns"`
	Examples  []*FuncElemExp   `json:"examples"`
}

type FuncElemParam struct {
	Name string `json:"name"`
	Desc string `json:"desc"`
	Type string `json:"type"`
}

type FuncElemRet struct {
	Desc string `json:"desc"`
	Type string `json:"type"`
}

type FuncElemExp struct {
	Code       string `json:"code"`
	Stdout     string `json:"stdout"`
	TriggerOut string `json:"trigger_out"`
}

// StatefulFnExps holds the FuncExample entries for the 10 stateful builtins
// (kept separate from Legacy FnExps so TestFnAll enforces 44:44 Legacy parity).
var StatefulFnExps = map[string]*FuncExample{}

func init() {
	for name := range statefulFuncs {
		if exp, ok := FnExps[name]; ok {
			StatefulFnExps[name] = exp
			delete(FnExps, name)
		}
	}
}

func allFnExpsMerged() map[string]*FuncExample {
	out := make(map[string]*FuncExample, len(FnExps)+len(StatefulFnExps))
	for k, v := range FnExps {
		out[k] = v
	}
	for k, v := range StatefulFnExps {
		out[k] = v
	}
	return out
}

func GenerateDocs2() ([]*FuncElem, error) {
	return GenerateDocs2ForFuncs(Funcs)
}

// GenerateDocs2ForProfile returns documentation elements for the functions
// permitted under p using deep-copied inspection descriptors.
func GenerateDocs2ForProfile(p execctx.ExecutionProfile) ([]*FuncElem, error) {
	return generateDocs2From(allFnExpsMerged(), ExportProfileFuncsForDocs(p))
}

// GenerateStatefulDocs2 returns documentation elements for the 10 stateful builtins.
func GenerateStatefulDocs2() ([]*FuncElem, error) {
	return generateDocs2From(StatefulFnExps, cloneFnMap(statefulFuncs))
}

// GenerateDocs2ForFuncs converts any function table into FuncElem docs safely,
// guarding against nil examples for builtins without FnExps entries.
func GenerateDocs2ForFuncs(fns map[string]*runtimev2.Fn) ([]*FuncElem, error) {
	return generateDocs2From(allFnExpsMerged(), fns)
}

func generateDocs2From(exps map[string]*FuncExample, fns map[string]*runtimev2.Fn) ([]*FuncElem, error) {
	docs := GenDocs(exps, fns)
	r := make([]*FuncElem, 0, len(docs))
	for _, d := range docs {
		e := &FuncElem{
			Name:      d.Name,
			Signature: d.FnDesc.Signature(),
			Desc:      d.FnDesc.Desc,
		}
		for _, p := range d.FnDesc.Params {
			e.Params = append(e.Params, &FuncElemParam{
				Name: p.Name,
				Desc: p.Desc,
				Type: p.TypStr(),
			})
		}
		for _, p := range d.FnDesc.Returns {
			e.Returns = append(e.Returns, &FuncElemRet{
				Desc: p.Desc,
				Type: p.TypStr(),
			})
		}
		if d.FnExp != nil {
			for _, p := range d.FnExp.Progs {
				var trOut string
				if len(p.TriggerResult) > 0 {
					b := bytes.NewBuffer([]byte{})
					enc := json.NewEncoder(b)
					enc.SetIndent("", "    ")
					_ = enc.Encode(p.TriggerResult)
					trOut = b.String()
				}

				e.Examples = append(e.Examples, &FuncElemExp{
					Code:       p.Script,
					Stdout:     p.Stdout,
					TriggerOut: trOut,
				})
			}
		}

		r = append(r, e)
	}
	return r, nil
}
