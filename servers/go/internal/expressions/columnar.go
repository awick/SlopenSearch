package expressions

import (
	"strings"

	"slopensearch/internal/painless"
)

// CompileColumnar compiles a pure numeric/geo Lucene expression script into a
// flat float64 stack program compatible with painless.ColumnarOp.
func (s *Script) CompileColumnar() ([]painless.ColumnarOp, bool) {
	if s == nil || s.root == nil {
		return nil, false
	}
	var ops []painless.ColumnarOp
	if !emitExprColumnar(s.root, &ops) {
		return nil, false
	}
	return ops, len(ops) > 0
}

func parseExprDocVar(name string) (field, prop string, ok bool) {
	if !strings.HasPrefix(name, "doc[") {
		return "", "", false
	}
	closeIdx := strings.IndexByte(name, ']')
	if closeIdx < 6 {
		return "", "", false
	}
	inner := name[4:closeIdx]
	if (strings.HasPrefix(inner, "'") && strings.HasSuffix(inner, "'")) ||
		(strings.HasPrefix(inner, `"`) && strings.HasSuffix(inner, `"`)) {
		field = inner[1 : len(inner)-1]
	} else {
		return "", "", false
	}
	rest := name[closeIdx+1:]
	if rest == "" {
		return field, "", true
	}
	if strings.HasPrefix(rest, ".") {
		return field, rest[1:], true
	}
	return "", "", false
}

func emitExprColumnar(node exNode, ops *[]painless.ColumnarOp) bool {
	switch n := node.(type) {
	case *exNum:
		*ops = append(*ops, painless.ColumnarOp{Kind: painless.ColConst, F64: n.v})
		return true
	case *exVar:
		if n.name == "_score" {
			*ops = append(*ops, painless.ColumnarOp{Kind: painless.ColScore})
			return true
		}
		if field, prop, ok := parseExprDocVar(n.name); ok {
			switch prop {
			case "", "value":
				*ops = append(*ops, painless.ColumnarOp{Kind: painless.ColNumField, Field: field})
				return true
			case "lat":
				*ops = append(*ops, painless.ColumnarOp{Kind: painless.ColGeoLat, Field: field})
				return true
			case "lon":
				*ops = append(*ops, painless.ColumnarOp{Kind: painless.ColGeoLon, Field: field})
				return true
			}
			return false
		}
		if n.name != "" && !strings.ContainsAny(n.name, ".[]") {
			*ops = append(*ops, painless.ColumnarOp{Kind: painless.ColParam, Param: n.name})
			return true
		}
		return false
	case *exUnary:
		if !emitExprColumnar(n.x, ops) {
			return false
		}
		if n.op == "-" {
			*ops = append(*ops, painless.ColumnarOp{Kind: painless.ColNeg})
			return true
		}
		if n.op == "+" {
			return true
		}
		return false
	case *exBinary:
		var kind painless.ColumnarOpKind
		switch n.op {
		case "+":
			kind = painless.ColAdd
		case "-":
			kind = painless.ColSub
		case "*":
			kind = painless.ColMul
		case "/":
			kind = painless.ColDiv
		default:
			return false
		}
		if !emitExprColumnar(n.l, ops) || !emitExprColumnar(n.r, ops) {
			return false
		}
		*ops = append(*ops, painless.ColumnarOp{Kind: kind})
		return true
	case *exCall:
		switch len(n.args) {
		case 1:
			var kind painless.ColumnarOpKind
			switch n.fn {
			case "abs":
				kind = painless.ColAbs
			case "ln":
				kind = painless.ColLog
			case "log10":
				kind = painless.ColLog10
			case "sqrt":
				kind = painless.ColSqrt
			case "exp":
				kind = painless.ColExp
			case "floor":
				kind = painless.ColFloor
			case "ceil":
				kind = painless.ColCeil
			case "round":
				kind = painless.ColRound
			default:
				return false
			}
			if !emitExprColumnar(n.args[0], ops) {
				return false
			}
			*ops = append(*ops, painless.ColumnarOp{Kind: kind})
			return true
		case 2:
			var kind painless.ColumnarOpKind
			switch n.fn {
			case "pow":
				kind = painless.ColPow
			case "min":
				kind = painless.ColMin
			case "max":
				kind = painless.ColMax
			default:
				return false
			}
			if !emitExprColumnar(n.args[0], ops) || !emitExprColumnar(n.args[1], ops) {
				return false
			}
			*ops = append(*ops, painless.ColumnarOp{Kind: kind})
			return true
		}
	}
	return false
}
