package painless

// ColumnarOpKind identifies one instruction in a stack-based float64 program
// compiled from a pure numeric/geo single-expression Painless script.
type ColumnarOpKind uint8

const (
	ColConst ColumnarOpKind = iota
	ColParam
	ColScore
	ColNumField
	ColGeoLat
	ColGeoLon
	ColGeoDecay
	ColAdd
	ColSub
	ColMul
	ColDiv
	ColNeg
	ColAbs
	ColLog
	ColLog1p
	ColLog10
	ColSqrt
	ColExp
	ColPow
	ColFloor
	ColCeil
	ColRound
	ColMin
	ColMax
	ColCastInt
	ColCastLong
)

// ColumnarOp is one stack instruction for columnar float64 script evaluation.
type ColumnarOp struct {
	Kind        ColumnarOpKind
	F64         float64
	Field       string
	Param       string
	DecayCurve  string // "Gauss", "Exp", "Linear"
	OriginParam string
	ScaleParam  string
	OffsetParam string
	DecayParam  string
	OriginLit   string
	ScaleLit    string
	OffsetLit   string
	DecayLit    float64
	HasDecayLit bool
}

// CompileColumnar compiles a single-expression Painless score script into a
// flat float64 stack program when all operations are pure numeric/geo column
// reads and math/decay functions. Returns (nil, false) for general scripts.
func (s *Script) CompileColumnar(topLevelScriptScore bool) ([]ColumnarOp, bool) {
	if s == nil || s.prog == nil || len(s.prog.funcs) != 0 || len(s.prog.body.stmts) != 1 {
		return nil, false
	}
	var root plNode
	switch stmt := s.prog.body.stmts[0].(type) {
	case *plSExpr:
		root = stmt.x
	case *plSReturn:
		root = stmt.x
	default:
		return nil, false
	}
	// Only widen the columnar path for log1p on a single document value.
	// More general arguments can require Painless casts or integer arithmetic.
	if call, ok := root.(*plECall); topLevelScriptScore && ok && call.name == "log1p" && len(call.args) == 1 {
		receiver, isType := call.obj.(*plEType)
		arg, isField := call.args[0].(*plEField)
		if isType && receiver.name == "Math" && isField && arg.name == "value" && !arg.nullSafe {
			if field, ok := docFieldRef(arg.obj); ok {
				return []ColumnarOp{{Kind: ColNumField, Field: field}, {Kind: ColLog1p}}, true
			}
		}
	}
	var ops []ColumnarOp
	if !s.emitColumnar(root, &ops) {
		return nil, false
	}
	return ops, len(ops) > 0
}

func (s *Script) emitColumnar(x plNode, ops *[]ColumnarOp) bool {
	switch n := x.(type) {
	case *plELit:
		switch v := n.val.(type) {
		case int64:
			*ops = append(*ops, ColumnarOp{Kind: ColConst, F64: float64(v)})
			return true
		case int32:
			*ops = append(*ops, ColumnarOp{Kind: ColConst, F64: float64(v)})
			return true
		case float64:
			*ops = append(*ops, ColumnarOp{Kind: ColConst, F64: v})
			return true
		case float32:
			*ops = append(*ops, ColumnarOp{Kind: ColConst, F64: float64(v)})
			return true
		}
		return false

	case *plEVar:
		if n.name == "_score" {
			*ops = append(*ops, ColumnarOp{Kind: ColScore})
			return true
		}
		return false

	case *plEField:
		if n.nullSafe {
			return false
		}
		// params.<name>
		if v, ok := n.obj.(*plEVar); ok && v.name == "params" {
			*ops = append(*ops, ColumnarOp{Kind: ColParam, Param: n.name})
			return true
		}
		// doc['field'].value | doc.field.value -> numeric field
		if n.name == "value" {
			if field, ok := docFieldRef(n.obj); ok {
				*ops = append(*ops, ColumnarOp{Kind: ColNumField, Field: field})
				return true
			}
		}
		// doc['field'].lat | doc.field.lat | doc['field'].value.lat
		if n.name == "lat" || n.name == "lon" {
			if field, ok := docFieldOrValueRef(n.obj); ok {
				kind := ColGeoLat
				if n.name == "lon" {
					kind = ColGeoLon
				}
				*ops = append(*ops, ColumnarOp{Kind: kind, Field: field})
				return true
			}
		}
		return false

	case *plECast:
		if !plIsNumericType(n.typ) {
			return false
		}
		if !s.emitColumnar(n.x, ops) {
			return false
		}
		switch n.typ {
		case "int":
			*ops = append(*ops, ColumnarOp{Kind: ColCastInt})
		case "long":
			*ops = append(*ops, ColumnarOp{Kind: ColCastLong})
		}
		return true

	case *plEUnary:
		if !s.emitColumnar(n.x, ops) {
			return false
		}
		if n.op == "-" {
			*ops = append(*ops, ColumnarOp{Kind: ColNeg})
			return true
		}
		if n.op == "+" {
			return true
		}
		return false

	case *plEBinary:
		var kind ColumnarOpKind
		switch n.op {
		case "+":
			kind = ColAdd
		case "-":
			kind = ColSub
		case "*":
			kind = ColMul
		case "/":
			kind = ColDiv
		default:
			return false
		}
		if !s.emitColumnar(n.l, ops) || !s.emitColumnar(n.r, ops) {
			return false
		}
		*ops = append(*ops, ColumnarOp{Kind: kind})
		return true

	case *plECall:
		// ((List)doc.field).get(0) or doc['field'].get(0)
		if n.obj != nil && n.name == "get" && len(n.args) == 1 {
			if lit, ok := n.args[0].(*plELit); ok {
				isZero := false
				switch z := lit.val.(type) {
				case int32:
					isZero = z == 0
				case int64:
					isZero = z == 0
				}
				if isZero {
					recv := n.obj
					if cast, ok := recv.(*plECast); ok {
						recv = cast.x
					}
					if field, ok := docFieldRef(recv); ok {
						*ops = append(*ops, ColumnarOp{Kind: ColNumField, Field: field})
						return true
					}
				}
			}
			return false
		}
		// Math.<fn>(...)
		if v, ok := n.obj.(*plEType); ok && v.name == "Math" {
			return s.emitMathCall(n.name, n.args, ops)
		}
		if v, ok := n.obj.(*plEVar); ok && v.name == "Math" {
			return s.emitMathCall(n.name, n.args, ops)
		}
		// decayGeoGauss / decayGeoExp / decayGeoLinear(origin, scale, offset, decay, doc['field'].value)
		if n.obj == nil && len(n.args) == 5 {
			var curve string
			switch n.name {
			case "decayGeoGauss":
				curve = "Gauss"
			case "decayGeoExp":
				curve = "Exp"
			case "decayGeoLinear":
				curve = "Linear"
			}
			if curve != "" {
				return s.emitGeoDecayCall(curve, n.args, ops)
			}
		}
		return false
	}
	return false
}

func (s *Script) emitMathCall(name string, args []plNode, ops *[]ColumnarOp) bool {
	switch len(args) {
	case 1:
		var kind ColumnarOpKind
		switch name {
		case "abs":
			kind = ColAbs
		case "log":
			kind = ColLog
		case "log10":
			kind = ColLog10
		case "sqrt":
			kind = ColSqrt
		case "exp":
			kind = ColExp
		case "floor":
			kind = ColFloor
		case "ceil":
			kind = ColCeil
		case "round":
			kind = ColRound
		default:
			return false
		}
		if !s.emitColumnar(args[0], ops) {
			return false
		}
		*ops = append(*ops, ColumnarOp{Kind: kind})
		return true
	case 2:
		var kind ColumnarOpKind
		switch name {
		case "pow":
			kind = ColPow
		case "min":
			kind = ColMin
		case "max":
			kind = ColMax
		default:
			return false
		}
		if !s.emitColumnar(args[0], ops) || !s.emitColumnar(args[1], ops) {
			return false
		}
		*ops = append(*ops, ColumnarOp{Kind: kind})
		return true
	}
	return false
}

func (s *Script) emitGeoDecayCall(curve string, args []plNode, ops *[]ColumnarOp) bool {
	field, ok := docFieldOrValueRef(args[4])
	if !ok {
		return false
	}
	op := ColumnarOp{
		Kind:       ColGeoDecay,
		Field:      field,
		DecayCurve: curve,
	}
	if p, lit, ok := stringOrParam(args[0]); ok {
		op.OriginParam, op.OriginLit = p, lit
	} else {
		return false
	}
	if p, lit, ok := stringOrParam(args[1]); ok {
		op.ScaleParam, op.ScaleLit = p, lit
	} else {
		return false
	}
	if p, lit, ok := stringOrParam(args[2]); ok {
		op.OffsetParam, op.OffsetLit = p, lit
	} else {
		return false
	}
	if p, f, hasLit, ok := floatOrParam(args[3]); ok {
		op.DecayParam, op.DecayLit, op.HasDecayLit = p, f, hasLit
	} else {
		return false
	}
	*ops = append(*ops, op)
	return true
}

func docFieldRef(node plNode) (string, bool) {
	switch n := node.(type) {
	case *plEIndex:
		if v, ok := n.obj.(*plEVar); ok && v.name == "doc" {
			if lit, ok := n.idx.(*plELit); ok {
				if f, ok := lit.val.(string); ok && f != "" {
					return f, true
				}
			}
		}
	case *plEField:
		if !n.nullSafe {
			if v, ok := n.obj.(*plEVar); ok && v.name == "doc" && n.name != "" {
				return n.name, true
			}
		}
	}
	return "", false
}

func docFieldOrValueRef(node plNode) (string, bool) {
	if f, ok := docFieldRef(node); ok {
		return f, true
	}
	if fld, ok := node.(*plEField); ok && !fld.nullSafe && fld.name == "value" {
		return docFieldRef(fld.obj)
	}
	return "", false
}

func stringOrParam(node plNode) (paramName, litVal string, ok bool) {
	switch n := node.(type) {
	case *plELit:
		if s, isStr := n.val.(string); isStr {
			return "", s, true
		}
	case *plEField:
		if !n.nullSafe {
			if v, isVar := n.obj.(*plEVar); isVar && v.name == "params" {
				return n.name, "", true
			}
		}
	case *plEIndex:
		if v, isVar := n.obj.(*plEVar); isVar && v.name == "params" {
			if lit, isLit := n.idx.(*plELit); isLit {
				if s, isStr := lit.val.(string); isStr {
					return s, "", true
				}
			}
		}
	}
	return "", "", false
}

func floatOrParam(node plNode) (paramName string, litVal float64, hasLit bool, ok bool) {
	switch n := node.(type) {
	case *plELit:
		switch v := n.val.(type) {
		case float64:
			return "", v, true, true
		case float32:
			return "", float64(v), true, true
		case int64:
			return "", float64(v), true, true
		case int32:
			return "", float64(v), true, true
		}
	case *plEField:
		if !n.nullSafe {
			if v, isVar := n.obj.(*plEVar); isVar && v.name == "params" {
				return n.name, 0, false, true
			}
		}
	case *plEIndex:
		if v, isVar := n.obj.(*plEVar); isVar && v.name == "params" {
			if lit, isLit := n.idx.(*plELit); isLit {
				if s, isStr := lit.val.(string); isStr {
					return s, 0, false, true
				}
			}
		}
	}
	return "", 0, false, false
}
