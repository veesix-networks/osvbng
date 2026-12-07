// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// toPath joins a gNMI prefix and path into the datastore's path form
// (gNMI 2.2.2, 2.4.1). The deprecated string-element form is refused;
// origin is ignored because every osvbng module is in the one schema.
func toPath(prefix, p *gpb.Path) (config.Path, error) {
	var out config.Path
	for _, src := range []*gpb.Path{prefix, p} {
		if src == nil {
			continue
		}
		if len(src.Element) > 0 {
			return nil, status.Error(codes.InvalidArgument, "path uses the deprecated element form; use elem")
		}
		for _, el := range src.Elem {
			if el.Name == "" {
				return nil, status.Error(codes.InvalidArgument, "path element without a name")
			}
			e := config.Elem{Name: el.Name}
			if len(el.Key) > 0 {
				e.Keys = make(map[string]string, len(el.Key))
				for k, v := range el.Key {
					e.Keys[k] = v
				}
			}
			out = append(out, e)
		}
	}
	return out, nil
}

// fromPath renders a datastore path as a gNMI path.
func fromPath(p config.Path) *gpb.Path {
	out := &gpb.Path{}
	for _, el := range p {
		pe := &gpb.PathElem{Name: el.Name}
		if len(el.Keys) > 0 {
			pe.Key = make(map[string]string, len(el.Keys))
			for k, v := range el.Keys {
				pe.Key[k] = v
			}
		}
		out.Elem = append(out.Elem, pe)
	}
	return out
}

// encodingOK maps a requested encoding to the JSON_IETF flag or
// refuses it (CFG-9: unspecified means JSON; CFG-13 and CFG-25:
// unsupported means Unimplemented).
func encodingOK(e gpb.Encoding) (ietf bool, err error) {
	switch e {
	case gpb.Encoding_JSON:
		return false, nil
	case gpb.Encoding_JSON_IETF:
		return true, nil
	}
	return false, status.Errorf(codes.Unimplemented, "encoding %s is not supported; use JSON or JSON_IETF", e)
}

// typedValue renders a leaf's JSON value as a gNMI TypedValue in the
// requested JSON flavour.
func typedValue(v any, ietf bool) (*gpb.TypedValue, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if ietf {
		return &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: b}}, nil
	}
	return &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: b}}, nil
}

// applyUpdate writes one gNMI Update into the tree with update or
// replace semantics. JSON and JSON_IETF values carry a subtree or a
// bare leaf value; the scalar typed values address a leaf directly
// and are converted to the leaf's lexical form.
func applyUpdate(tree *config.Tree, p config.Path, val *gpb.TypedValue, replace bool) error {
	if val == nil {
		return errors.New("update without a value")
	}
	switch v := val.Value.(type) {
	case *gpb.TypedValue_JsonVal:
		return applyJSON(tree, p, v.JsonVal, false, replace)
	case *gpb.TypedValue_JsonIetfVal:
		return applyJSON(tree, p, v.JsonIetfVal, true, replace)
	case *gpb.TypedValue_LeaflistVal:
		arr := make([]any, 0, len(v.LeaflistVal.Element))
		for _, el := range v.LeaflistVal.Element {
			lex, err := scalarLexical(el)
			if err != nil {
				return err
			}
			arr = append(arr, lex)
		}
		if replace {
			return tree.ReplaceJSON(p, arr, false)
		}
		return tree.MergeJSON(p, arr, false)
	}
	lex, err := scalarLexical(val)
	if err != nil {
		return err
	}
	return tree.SetLexical(p, lex)
}

func applyJSON(tree *config.Tree, p config.Path, raw []byte, ietf, replace bool) error {
	v, err := config.DecodeJSON(raw)
	if err != nil {
		return err
	}
	if replace {
		return tree.ReplaceJSON(p, v, ietf)
	}
	return tree.MergeJSON(p, v, ietf)
}

// scalarLexical turns a scalar TypedValue into YANG lexical form. A
// string is passed through, so a JSON string "7" and a string_val "7"
// mean the same thing to the leaf's type.
func scalarLexical(val *gpb.TypedValue) (string, error) {
	switch v := val.Value.(type) {
	case *gpb.TypedValue_StringVal:
		return v.StringVal, nil
	case *gpb.TypedValue_IntVal:
		return strconv.FormatInt(v.IntVal, 10), nil
	case *gpb.TypedValue_UintVal:
		return strconv.FormatUint(v.UintVal, 10), nil
	case *gpb.TypedValue_BoolVal:
		if v.BoolVal {
			return "true", nil
		}
		return "false", nil
	case *gpb.TypedValue_DoubleVal:
		if math.IsNaN(v.DoubleVal) || math.IsInf(v.DoubleVal, 0) {
			return "", errors.New("double value is not a number")
		}
		return strconv.FormatFloat(v.DoubleVal, 'f', -1, 64), nil
	case *gpb.TypedValue_AsciiVal:
		return v.AsciiVal, nil
	}
	return "", fmt.Errorf("value type %T is not supported; use JSON, JSON_IETF or a scalar", val.Value)
}
