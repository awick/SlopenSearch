package painless

import "math"

// Score expressions with one read-only arithmetic statement can bind docs,
// params and the incoming score directly. The regular evaluator remains the
// source of numeric promotion, casts, accessors and runtime errors.
type scoreExpr func(*plInterp, scoreBindings) (any, *RuntimeError)

type scoreBindings struct {
	doc    *DocMap
	params *Map
	score  float64
}

func (s *Script) compileScoreExpr() scoreExpr {
	if len(s.prog.funcs) != 0 || len(s.prog.body.stmts) != 1 {
		return nil
	}
	switch stmt := s.prog.body.stmts[0].(type) {
	case *plSExpr:
		return s.scoreExpression(stmt.x)
	case *plSReturn:
		return s.scoreExpression(stmt.x)
	default:
		return nil
	}
}

func scoreConstant(value any) scoreExpr {
	return func(*plInterp, scoreBindings) (any, *RuntimeError) { return value, nil }
}

func (s *Script) scoreExpression(x plNode) scoreExpr {
	if value, ok := s.info.consts[x]; ok {
		switch x.(type) {
		case *plELit, *plEField, *plEBinary, *plEUnary, *plECast:
			return scoreConstant(value)
		}
	}
	switch n := x.(type) {
	case *plELit:
		return scoreConstant(n.val)
	case *plEVar:
		switch n.name {
		case "doc":
			return func(_ *plInterp, b scoreBindings) (any, *RuntimeError) { return b.doc, nil }
		case "params":
			return func(_ *plInterp, b scoreBindings) (any, *RuntimeError) { return b.params, nil }
		case "_score":
			return func(_ *plInterp, b scoreBindings) (any, *RuntimeError) { return b.score, nil }
		}
	case *plEIndex:
		obj := s.scoreExpression(n.obj)
		idx, literal := n.idx.(*plELit)
		if obj == nil || !literal {
			return nil
		}
		return func(in *plInterp, b scoreBindings) (any, *RuntimeError) {
			value, err := obj(in, b)
			if err != nil {
				return nil, err
			}
			return plIndexGet(value, idx.val, n.pos)
		}
	case *plEField:
		// Fast path for doc['field'].value (the dominant score-script pattern).
		if n.name == "value" && !n.nullSafe {
			if idxNode, ok := n.obj.(*plEIndex); ok {
				if vNode, ok := idxNode.obj.(*plEVar); ok && vNode.name == "doc" {
					if lit, ok := idxNode.idx.(*plELit); ok {
						if field, ok := lit.val.(string); ok {
							return func(_ *plInterp, b scoreBindings) (any, *RuntimeError) {
								dvAny, err := b.doc.Get(field, idxNode.pos)
								if err != nil {
									return nil, err
								}
								if dv, ok := dvAny.(*DocValues); ok && len(dv.Values) > 0 {
									return dv.Values[0], nil
								}
								return plGetField(dvAny, n.name, n.pos)
							}
						}
					}
				}
			}
		}
		obj := s.scoreExpression(n.obj)
		if obj == nil {
			return nil
		}
		return func(in *plInterp, b scoreBindings) (any, *RuntimeError) {
			value, err := obj(in, b)
			if err != nil {
				return nil, err
			}
			if value == nil {
				if n.nullSafe {
					return nil, nil
				}
				return nil, plNPE(n.pos)
			}
			return plGetField(value, n.name, n.pos)
		}
	case *plEUnary:
		if n.op != "+" && n.op != "-" {
			return nil
		}
		eval := s.scoreExpression(n.x)
		if eval == nil {
			return nil
		}
		return func(in *plInterp, b scoreBindings) (any, *RuntimeError) {
			v, err := eval(in, b)
			if err != nil {
				return nil, err
			}
			return plUnary(n.op, v, n.pos)
		}
	case *plEBinary:
		switch n.op {
		case "+", "-", "*", "/", "%":
		default:
			return nil
		}
		left, right := s.scoreExpression(n.l), s.scoreExpression(n.r)
		if left == nil || right == nil {
			return nil
		}
		tl, tr := s.info.types[n.l], s.info.types[n.r]
		return func(in *plInterp, b scoreBindings) (any, *RuntimeError) {
			l, err := left(in, b)
			if err != nil {
				return nil, err
			}
			r, err := right(in, b)
			if err != nil {
				return nil, err
			}
			return in.binaryOp(n.op, l, r, tl, tr, n.pos)
		}
	case *plECast:
		eval := s.scoreExpression(n.x)
		if eval == nil || !plIsNumericType(n.typ) {
			return nil
		}
		return func(in *plInterp, b scoreBindings) (any, *RuntimeError) {
			v, err := eval(in, b)
			if err != nil {
				return nil, err
			}
			return plExplicitCast(v, n.typ, n.x.nodePos())
		}
	case *plECall:
		return s.scoreMathCall(n)
	}
	return nil
}

func (s *Script) scoreMathCall(n *plECall) scoreExpr {
	obj, ok := n.obj.(*plEType)
	if !ok || obj.name != "Math" || len(n.args) > 2 {
		return nil
	}
	switch n.name {
	case "abs", "min", "max", "pow", "sqrt", "log", "log10", "log1p", "exp", "floor", "ceil", "sin", "cos", "tan":
	default:
		return nil
	}
	evals := make([]scoreExpr, len(n.args))
	for i, arg := range n.args {
		evals[i] = s.scoreExpression(arg)
		if evals[i] == nil {
			return nil
		}
	}
	// Fast path for 1-arg double->double Math functions (avoids args slice +
	// plCastNum + callStatic dispatch on every document).
	if len(evals) == 1 {
		var fn func(float64) float64
		switch n.name {
		case "sqrt":
			fn = math.Sqrt
		case "log":
			fn = math.Log
		case "log10":
			fn = math.Log10
		case "log1p":
			fn = math.Log1p
		case "exp":
			fn = math.Exp
		case "floor":
			fn = math.Floor
		case "ceil":
			fn = math.Ceil
		case "sin":
			fn = math.Sin
		case "cos":
			fn = math.Cos
		case "tan":
			fn = math.Tan
		}
		if fn != nil {
			argEval := evals[0]
			pos := n.args[0].nodePos()
			return func(in *plInterp, b scoreBindings) (any, *RuntimeError) {
				v, err := argEval(in, b)
				if err != nil {
					return nil, err
				}
				if v == nil {
					return nil, plNPE(pos)
				}
				return fn(F64(v)), nil
			}
		}
	}
	if len(evals) == 2 && n.name == "pow" {
		a0, a1 := evals[0], evals[1]
		p0, p1 := n.args[0].nodePos(), n.args[1].nodePos()
		return func(in *plInterp, b scoreBindings) (any, *RuntimeError) {
			v0, err := a0(in, b)
			if err != nil {
				return nil, err
			}
			if v0 == nil {
				return nil, plNPE(p0)
			}
			v1, err := a1(in, b)
			if err != nil {
				return nil, err
			}
			if v1 == nil {
				return nil, plNPE(p1)
			}
			return math.Pow(F64(v0), F64(v1)), nil
		}
	}
	sig := s.info.sigs[n]
	return func(in *plInterp, b scoreBindings) (any, *RuntimeError) {
		var storage [2]any
		args := storage[:len(evals)]
		for i, eval := range evals {
			value, err := eval(in, b)
			if err != nil {
				return nil, err
			}
			if i < len(sig.params) && plIsPrimitive(sig.params[i]) && IsNumber(value) {
				value = plCastNum(value, sig.params[i])
			}
			args[i] = value
		}
		return in.callStatic("Math", n.name, args, n)
	}
}
