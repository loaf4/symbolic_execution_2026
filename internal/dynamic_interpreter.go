package internal

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"strings"

	"golang.org/x/tools/go/ssa"
	"symbolic-execution-course/internal/memory"
	"symbolic-execution-course/internal/symbolic"
)

const maxBlockVisits = 20
const maxRecursiveCalls = 20

const (
	StatusReturned    = "returned"
	StatusPanic       = "panic"
	StatusLoopLimit   = "loop limit reached"
	StatusUnsupported = "unsupported instruction"
	StatusUnknown     = "solver returned unknown"
	StatusOutOfBudget = "analysis budget exhausted"
)

type Interpreter struct {
	CallStack     []CallStackFrame
	Analyser      *Analyser
	PathCondition symbolic.SymbolicExpression
	Heap          *memory.SymbolicMemory
	nextAddress   expr
	Status        string
	Message       string
}

type CallStackFrame struct {
	Function    *ssa.Function
	LocalMemory map[string]runtimeValue
	Results     []runtimeValue
	ReturnValue symbolic.SymbolicExpression
	Block       *ssa.BasicBlock
	InstrIndex  int
	BlockVisits map[int]int
}

func (interpreter *Interpreter) interpretDynamically(element ssa.Instruction) []Interpreter {
	frame := interpreter.frame()

	switch instr := element.(type) {
	case *ssa.BinOp:
		left := interpreter.resolveExpression(instr.X)
		right := interpreter.resolveExpression(instr.Y)
		if left == nil || right == nil {
			return interpreter.unsupported(element)
		}
		if (instr.Op == token.QUO || instr.Op == token.REM) && left.Type() == symbolic.IntType {
			return interpreter.interpretDivision(instr, left, right)
		}
		result := makeBinaryExpression(instr.Op, left, right)
		if result == nil {
			return interpreter.unsupported(element)
		}
		frame.LocalMemory[instr.Name()] = scalar(result)
		frame.InstrIndex++
		return []Interpreter{*interpreter}

	case *ssa.UnOp:
		if instr.Op == token.MUL {
			return interpreter.dereference(instr)
		}
		operand := interpreter.resolveExpression(instr.X)
		if operand == nil {
			return interpreter.unsupported(element)
		}
		result := makeUnaryExpression(instr.Op, operand)
		if result == nil {
			return interpreter.unsupported(element)
		}
		frame.LocalMemory[instr.Name()] = scalar(result)
		frame.InstrIndex++
		return []Interpreter{*interpreter}

	case *ssa.Phi:
		frame.InstrIndex++
		return []Interpreter{*interpreter}

	case *ssa.MakeInterface:
		payload := interpreter.value(instr.X)
		return interpreter.finish(instr, runtimeValue{scalar: integer(1), dynamic: instr.X.Type(), parts: []runtimeValue{payload}})
	case *ssa.Call:
		return interpreter.call(instr)
	case *ssa.Extract:
		tuple := interpreter.value(instr.Tuple)
		if instr.Index >= len(tuple.parts) {
			return interpreter.unsupported(instr)
		}
		return interpreter.finish(instr, tuple.parts[instr.Index])
	case *ssa.Alloc:
		size := cells(instr.Type().Underlying().(*types.Pointer).Elem())
		return interpreter.finish(instr, scalar(interpreter.allocate(integer(size))))
	case *ssa.FieldAddr:
		addr := interpreter.resolveExpression(instr.X)
		st := instr.X.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct)
		return interpreter.checked(nonNil(addr), "nil pointer dereference", func(s *Interpreter) []Interpreter {
			return s.finish(instr, scalar(plus(addr, integer(fieldOffset(st, instr.Field)))))
		})
	case *ssa.Field:
		return interpreter.finish(instr, interpreter.value(instr.X).parts[instr.Field])
	case *ssa.Store:
		addr := interpreter.resolveExpression(instr.Addr)
		v := interpreter.value(instr.Val)
		if !v.valid() {
			return interpreter.unsupported(instr)
		}
		return interpreter.checked(nonNil(addr), "nil pointer dereference", func(s *Interpreter) []Interpreter {
			s.store(addr, v)
			s.frame().InstrIndex++
			return []Interpreter{*s}
		})
	case *ssa.MakeSlice:
		length, capacity := interpreter.resolveExpression(instr.Len), interpreter.resolveExpression(instr.Cap)
		valid := both(compare(token.GEQ, length, integer(0)), compare(token.LEQ, length, capacity))
		return interpreter.checked(valid, "makeslice: invalid length or capacity", func(s *Interpreter) []Interpreter {
			elem := instr.Type().Underlying().(*types.Slice).Elem()
			data := s.allocate(times(capacity, integer(cells(elem))))
			return s.finish(instr, sliceValue(data, length, capacity))
		})
	case *ssa.Slice:
		return interpreter.slice(instr)
	case *ssa.IndexAddr:
		return interpreter.indexAddr(instr)
	case *ssa.Convert:
		from, ok := convertType(instr.X.Type())
		to, okTo := convertType(instr.Type())
		if ok && okTo && from == to {
			return interpreter.finish(instr, interpreter.value(instr.X))
		}
		return interpreter.unsupported(instr)

	case *ssa.Jump:
		interpreter.goToBlock(frame.Block.Succs[0])
		return []Interpreter{*interpreter}

	case *ssa.If:
		cond := interpreter.resolveExpression(instr.Cond)
		if cond == nil {
			return interpreter.unsupported(element)
		}
		if c, ok := cond.(*symbolic.BoolConstant); ok {
			if c.Value {
				interpreter.goToBlock(frame.Block.Succs[0])
			} else {
				interpreter.goToBlock(frame.Block.Succs[1])
			}
			return []Interpreter{*interpreter}
		}
		notCond := symbolic.NewLogicalOperation([]symbolic.SymbolicExpression{cond}, symbolic.NOT)

		var result []Interpreter
		thenState, ok := interpreter.addCondition(cond)
		if ok {
			if thenState.Status == "" {
				thenState.goToBlock(frame.Block.Succs[0])
			}
			result = append(result, thenState)
		}
		elseState, ok := interpreter.addCondition(notCond)
		if ok {
			if elseState.Status == "" {
				elseState.goToBlock(frame.Block.Succs[1])
			}
			result = append(result, elseState)
		}
		return result

	case *ssa.Return:
		var values []runtimeValue
		for _, r := range instr.Results {
			v := interpreter.value(r)
			if !v.valid() {
				return interpreter.unsupported(instr)
			}
			values = append(values, v)
		}

		if len(interpreter.CallStack) == 1 {
			frame.Results = values
			if len(values) == 1 {
				frame.ReturnValue = values[0].scalar
			}
			interpreter.Status = StatusReturned
			return []Interpreter{*interpreter}
		}

		interpreter.CallStack = interpreter.CallStack[:len(interpreter.CallStack)-1]
		caller := interpreter.frame()
		call := caller.Block.Instrs[caller.InstrIndex].(*ssa.Call)
		value := runtimeValue{parts: values}
		if len(values) == 1 {
			value = values[0]
		}
		return interpreter.finish(call, value)

	case *ssa.Panic:
		interpreter.Status = StatusPanic
		interpreter.Message = panicMessage(instr)
		return []Interpreter{*interpreter}
	}

	return interpreter.unsupported(element)
}

func (interpreter *Interpreter) resolveExpression(value ssa.Value) symbolic.SymbolicExpression {
	v := interpreter.value(value)
	if _, ok := value.Type().Underlying().(*types.Slice); ok && len(v.parts) == 3 {
		return v.parts[0].scalar
	}
	return v.scalar
}

func (interpreter Interpreter) String() string {
	result := "status: " + interpreter.Status
	if interpreter.Message != "" {
		result += " (" + interpreter.Message + ")"
	}
	result += "\n  path condition: " + interpreter.PathCondition.String()
	if interpreter.Status == StatusReturned && len(interpreter.CallStack) > 0 {
		values := interpreter.frame().Results
		if len(values) == 1 {
			result += "\n  return value: " + values[0].String()
		} else if len(values) > 1 {
			result += "\n  return values: " + (runtimeValue{parts: values}).String()
		}
	}
	return result
}

func (interpreter *Interpreter) frame() *CallStackFrame {
	return &interpreter.CallStack[len(interpreter.CallStack)-1]
}

func (interpreter *Interpreter) copyState() Interpreter {
	newState := *interpreter
	newState.Heap = interpreter.Heap.Clone()
	newState.CallStack = make([]CallStackFrame, len(interpreter.CallStack))
	for i, frame := range interpreter.CallStack {
		newFrame := frame
		newFrame.LocalMemory = maps.Clone(frame.LocalMemory)
		newFrame.BlockVisits = maps.Clone(frame.BlockVisits)
		newState.CallStack[i] = newFrame
	}
	return newState
}

func (interpreter *Interpreter) addCondition(cond symbolic.SymbolicExpression) (Interpreter, bool) {
	newState := interpreter.copyState()
	if constant, ok := interpreter.PathCondition.(*symbolic.BoolConstant); ok && constant.Value {
		newState.PathCondition = cond
	} else {
		newState.PathCondition = symbolic.NewLogicalOperation(
			[]symbolic.SymbolicExpression{interpreter.PathCondition, cond}, symbolic.AND)
	}

	sat, err := interpreter.Analyser.isSatisfiable(newState.PathCondition)
	if err != nil {
		newState.Status = StatusUnknown
		newState.Message = err.Error()
		return newState, true
	}
	return newState, sat
}

func (interpreter *Interpreter) goToBlock(target *ssa.BasicBlock) {
	frame := interpreter.frame()

	frame.BlockVisits[target.Index]++
	if frame.BlockVisits[target.Index] > maxBlockVisits {
		interpreter.Status = StatusLoopLimit
		interpreter.Message = fmt.Sprintf("block %d visited more than %d times", target.Index, maxBlockVisits)
		return
	}

	newValues := make(map[string]runtimeValue)
	for _, instr := range target.Instrs {
		phi, ok := instr.(*ssa.Phi)
		if !ok {
			break
		}
		var value runtimeValue
		for i, pred := range target.Preds {
			if pred == frame.Block {
				value = interpreter.value(phi.Edges[i])
			}
		}
		if !value.valid() {
			interpreter.Status = StatusUnsupported
			interpreter.Message = phi.String()
			return
		}
		newValues[phi.Name()] = value
	}
	for name, value := range newValues {
		frame.LocalMemory[name] = value
	}

	frame.Block = target
	frame.InstrIndex = 0
}

func (interpreter *Interpreter) interpretDivision(instr *ssa.BinOp, left, right symbolic.SymbolicExpression) []Interpreter {
	if c, ok := right.(*symbolic.IntConstant); ok && c.Value != 0 {
		interpreter.frame().LocalMemory[instr.Name()] = scalar(makeBinaryExpression(instr.Op, left, right))
		interpreter.frame().InstrIndex++
		return []Interpreter{*interpreter}
	}

	zero := symbolic.NewIntConstant(0)
	var result []Interpreter

	okState, ok := interpreter.addCondition(symbolic.NewBinaryOperation(right, zero, symbolic.NE))
	if ok {
		if okState.Status == "" {
			okState.frame().LocalMemory[instr.Name()] = scalar(makeBinaryExpression(instr.Op, left, right))
			okState.frame().InstrIndex++
		}
		result = append(result, okState)
	}

	panicState, ok := interpreter.addCondition(symbolic.NewBinaryOperation(right, zero, symbolic.EQ))
	if ok {
		if panicState.Status == "" {
			panicState.Status = StatusPanic
			panicState.Message = "integer divide by zero"
		}
		result = append(result, panicState)
	}
	return result
}

func (interpreter *Interpreter) unsupported(instr ssa.Instruction) []Interpreter {
	interpreter.Status = StatusUnsupported
	interpreter.Message = instr.String()
	return []Interpreter{*interpreter}
}

func makeBinaryExpression(op token.Token, left, right symbolic.SymbolicExpression) symbolic.SymbolicExpression {
	var operator symbolic.BinaryOperator
	switch op {
	case token.ADD:
		operator = symbolic.ADD
	case token.SUB:
		operator = symbolic.SUB
	case token.MUL:
		operator = symbolic.MUL
	case token.QUO:
		operator = symbolic.DIV
	case token.REM:
		operator = symbolic.MOD
	case token.EQL:
		operator = symbolic.EQ
	case token.NEQ:
		operator = symbolic.NE
	case token.LSS:
		operator = symbolic.LT
	case token.LEQ:
		operator = symbolic.LE
	case token.GTR:
		operator = symbolic.GT
	case token.GEQ:
		operator = symbolic.GE
	case token.AND:
		operator = symbolic.BIT_AND
	case token.OR:
		operator = symbolic.BIT_OR
	case token.XOR:
		operator = symbolic.BIT_XOR
	case token.AND_NOT:
		operator = symbolic.BIT_AND_NOT
	case token.SHL:
		operator = symbolic.SHL
	case token.SHR:
		operator = symbolic.SHR
	default:
		return nil
	}

	folded := foldBinary(left, right, operator)
	if folded != nil {
		return folded
	}
	return symbolic.NewBinaryOperation(left, right, operator)
}

func makeUnaryExpression(op token.Token, operand symbolic.SymbolicExpression) symbolic.SymbolicExpression {
	switch op {
	case token.SUB:
		if c, ok := operand.(*symbolic.IntConstant); ok {
			return symbolic.NewIntConstant(-c.Value)
		}
		if c, ok := operand.(*symbolic.FloatConstant); ok {
			return symbolic.NewFloatConstant(-c.Value)
		}
		return symbolic.NewUnaryOperation(operand, symbolic.NEG)
	case token.XOR:
		if c, ok := operand.(*symbolic.IntConstant); ok {
			return symbolic.NewIntConstant(^c.Value)
		}
		return symbolic.NewUnaryOperation(operand, symbolic.BIT_NOT)
	case token.NOT:
		if c, ok := operand.(*symbolic.BoolConstant); ok {
			return symbolic.NewBoolConstant(!c.Value)
		}
		return symbolic.NewLogicalOperation([]symbolic.SymbolicExpression{operand}, symbolic.NOT)
	}
	return nil
}

func foldBinary(left, right symbolic.SymbolicExpression, op symbolic.BinaryOperator) symbolic.SymbolicExpression {
	leftInt, leftIsInt := left.(*symbolic.IntConstant)
	rightInt, rightIsInt := right.(*symbolic.IntConstant)
	if leftIsInt && rightIsInt {
		a, b := leftInt.Value, rightInt.Value
		switch op {
		case symbolic.ADD:
			return symbolic.NewIntConstant(a + b)
		case symbolic.SUB:
			return symbolic.NewIntConstant(a - b)
		case symbolic.MUL:
			return symbolic.NewIntConstant(a * b)
		case symbolic.DIV:
			if b != 0 {
				return symbolic.NewIntConstant(a / b)
			}
		case symbolic.MOD:
			if b != 0 {
				return symbolic.NewIntConstant(a % b)
			}
		case symbolic.EQ:
			return symbolic.NewBoolConstant(a == b)
		case symbolic.NE:
			return symbolic.NewBoolConstant(a != b)
		case symbolic.LT:
			return symbolic.NewBoolConstant(a < b)
		case symbolic.LE:
			return symbolic.NewBoolConstant(a <= b)
		case symbolic.GT:
			return symbolic.NewBoolConstant(a > b)
		case symbolic.GE:
			return symbolic.NewBoolConstant(a >= b)
		case symbolic.BIT_AND:
			return symbolic.NewIntConstant(a & b)
		case symbolic.BIT_OR:
			return symbolic.NewIntConstant(a | b)
		case symbolic.BIT_XOR:
			return symbolic.NewIntConstant(a ^ b)
		case symbolic.BIT_AND_NOT:
			return symbolic.NewIntConstant(a &^ b)
		case symbolic.SHL:
			if b >= 0 {
				return symbolic.NewIntConstant(a << b)
			}
		case symbolic.SHR:
			if b >= 0 {
				return symbolic.NewIntConstant(a >> b)
			}
		}
		return nil
	}

	leftFloat, leftIsFloat := left.(*symbolic.FloatConstant)
	rightFloat, rightIsFloat := right.(*symbolic.FloatConstant)
	if leftIsFloat && rightIsFloat {
		a, b := leftFloat.Value, rightFloat.Value
		switch op {
		case symbolic.ADD:
			return symbolic.NewFloatConstant(a + b)
		case symbolic.SUB:
			return symbolic.NewFloatConstant(a - b)
		case symbolic.MUL:
			return symbolic.NewFloatConstant(a * b)
		case symbolic.DIV:
			return symbolic.NewFloatConstant(a / b)
		case symbolic.EQ:
			return symbolic.NewBoolConstant(a == b)
		case symbolic.NE:
			return symbolic.NewBoolConstant(a != b)
		case symbolic.LT:
			return symbolic.NewBoolConstant(a < b)
		case symbolic.LE:
			return symbolic.NewBoolConstant(a <= b)
		case symbolic.GT:
			return symbolic.NewBoolConstant(a > b)
		case symbolic.GE:
			return symbolic.NewBoolConstant(a >= b)
		}
		return nil
	}

	leftBool, leftIsBool := left.(*symbolic.BoolConstant)
	rightBool, rightIsBool := right.(*symbolic.BoolConstant)
	if leftIsBool && rightIsBool {
		switch op {
		case symbolic.EQ:
			return symbolic.NewBoolConstant(leftBool.Value == rightBool.Value)
		case symbolic.NE:
			return symbolic.NewBoolConstant(leftBool.Value != rightBool.Value)
		}
	}
	return nil
}

func convertType(t types.Type) (symbolic.ExpressionType, bool) {
	basic, ok := t.Underlying().(*types.Basic)
	if !ok {
		return 0, false
	}
	info := basic.Info()
	if info&types.IsBoolean != 0 {
		return symbolic.BoolType, true
	}
	if info&types.IsInteger != 0 {
		return symbolic.IntType, true
	}
	if info&types.IsFloat != 0 {
		return symbolic.FloatType, true
	}
	return 0, false
}

func constToExpression(c *ssa.Const) symbolic.SymbolicExpression {
	exprType, ok := convertType(c.Type())
	if !ok {
		return nil
	}
	switch exprType {
	case symbolic.BoolType:
		if c.Value == nil {
			return symbolic.NewBoolConstant(false)
		}
		return symbolic.NewBoolConstant(constant.BoolVal(c.Value))
	case symbolic.IntType:
		if c.Value == nil {
			return symbolic.NewIntConstant(0)
		}
		return symbolic.NewIntConstant(c.Int64())
	case symbolic.FloatType:
		if c.Value == nil {
			return symbolic.NewFloatConstant(0)
		}
		return symbolic.NewFloatConstant(c.Float64())
	}
	return nil
}

func panicMessage(instr *ssa.Panic) string {
	if makeInterface, ok := instr.X.(*ssa.MakeInterface); ok {
		if c, ok := makeInterface.X.(*ssa.Const); ok && c.Value != nil {
			return c.Value.String()
		}
	}
	return "panic"
}

type expr = symbolic.SymbolicExpression

type runtimeValue struct {
	scalar  expr
	parts   []runtimeValue
	dynamic types.Type
}

func scalar(x expr) runtimeValue { return runtimeValue{scalar: x} }

func (v runtimeValue) valid() bool { return v.scalar != nil || v.parts != nil }

func (v runtimeValue) String() string {
	if v.scalar != nil {
		return v.scalar.String()
	}

	items := make([]string, len(v.parts))
	for i, part := range v.parts {
		items[i] = part.String()
	}
	return "(" + strings.Join(items, ", ") + ")"
}

func integer(x int64) expr { return symbolic.NewIntConstant(x) }

func intValue(x expr) (int64, bool) {
	c, ok := x.(*symbolic.IntConstant)
	if !ok {
		return 0, false
	}
	return c.Value, true
}

func plus(a, b expr) expr {
	if n, ok := intValue(b); ok && n == 0 {
		return a
	}
	return makeBinaryExpression(token.ADD, a, b)
}

func times(a, b expr) expr {
	if n, ok := intValue(b); ok && n == 1 {
		return a
	}
	return makeBinaryExpression(token.MUL, a, b)
}

func compare(op token.Token, a, b expr) expr {
	if a == b && a.Type() != symbolic.FloatType {
		return symbolic.NewBoolConstant(op == token.EQL || op == token.LEQ || op == token.GEQ)
	}
	return makeBinaryExpression(op, a, b)
}

func nonNil(x expr) expr { return compare(token.NEQ, x, integer(0)) }

func both(a, b expr) expr {
	if c, ok := a.(*symbolic.BoolConstant); ok {
		if c.Value {
			return b
		}
		return a
	}

	if c, ok := b.(*symbolic.BoolConstant); ok {
		if c.Value {
			return a
		}
		return b
	}
	return symbolic.NewLogicalOperation([]expr{a, b}, symbolic.AND)
}

func choose(cond, yes, no expr) expr {
	if c, ok := cond.(*symbolic.BoolConstant); ok {
		if c.Value {
			return yes
		}
		return no
	}
	return symbolic.NewConditionalExpression(cond, yes, no)
}

func sliceValue(data, length, capacity expr) runtimeValue {
	return runtimeValue{parts: []runtimeValue{scalar(data), scalar(length), scalar(capacity)}}
}

func (s *Interpreter) value(x ssa.Value) runtimeValue {
	if c, ok := x.(*ssa.Const); ok {
		if c.Value == nil {
			switch t := c.Type().Underlying().(type) {
			case *types.Array:
				parts := make([]runtimeValue, t.Len())
				for j := range parts {
					parts[j] = s.value(ssa.NewConst(nil, t.Elem()))
				}
				return runtimeValue{parts: parts}
			case *types.Struct:
				parts := make([]runtimeValue, t.NumFields())
				for j := range parts {
					parts[j] = s.value(ssa.NewConst(nil, t.Field(j).Type()))
				}
				return runtimeValue{parts: parts}
			}
		}
		if c.IsNil() {
			if _, slice := c.Type().Underlying().(*types.Slice); slice {
				return sliceValue(integer(0), integer(0), integer(0))
			}
			return scalar(integer(0))
		}
		return scalar(constToExpression(c))
	}
	return s.frame().LocalMemory[x.Name()]
}

func (s *Interpreter) finish(v ssa.Value, result runtimeValue) []Interpreter {
	s.frame().LocalMemory[v.Name()] = result
	s.frame().InstrIndex++
	return []Interpreter{*s}
}

func (s *Interpreter) checked(cond expr, message string, normal func(*Interpreter) []Interpreter) []Interpreter {
	if c, ok := cond.(*symbolic.BoolConstant); ok {
		if c.Value {
			return normal(s)
		}
		s.Status, s.Message = StatusPanic, message
		return []Interpreter{*s}
	}

	var out []Interpreter
	if branch, ok := s.addCondition(cond); ok {
		if branch.Status == "" {
			out = normal(&branch)
		} else {
			out = append(out, branch)
		}
	}

	if branch, ok := s.addCondition(makeUnaryExpression(token.NOT, cond)); ok {
		if branch.Status == "" {
			branch.Status, branch.Message = StatusPanic, message
		}
		out = append(out, branch)
	}
	return out
}

func fieldOffset(st *types.Struct, field int) int64 {
	var offset int64
	for i := 0; i < field; i++ {
		offset += cells(st.Field(i).Type())
	}
	return offset
}

func cells(t types.Type) int64 {
	switch u := t.Underlying().(type) {
	case *types.Struct:
		return max(1, fieldOffset(u, u.NumFields()))
	case *types.Array:
		return max(1, u.Len()*cells(u.Elem()))
	case *types.Slice:
		return 3
	}
	return 1
}

func (s *Interpreter) allocate(size expr) expr {
	n := choose(compare(token.GTR, size, integer(0)), size, integer(1))
	s.nextAddress = makeBinaryExpression(token.SUB, s.nextAddress, n)
	return s.nextAddress
}

func zero(t symbolic.ExpressionType) expr {
	switch t {
	case symbolic.BoolType:
		return symbolic.NewBoolConstant(false)
	case symbolic.FloatType:
		return symbolic.NewFloatConstant(0)
	}
	return integer(0)
}

func readCell(array, addr expr, t symbolic.ExpressionType, pointer bool) expr {
	if w, ok := array.(*symbolic.ArrayStore); ok {
		match := sameAddress(addr, w.Index)
		if c, ok := match.(*symbolic.BoolConstant); ok && c.Value {
			return w.Value
		}
		return choose(match, w.Value, readCell(w.Array, addr, t, pointer))
	}

	input := expr(symbolic.NewArraySelect(array, addr))
	if pointer {
		input = choose(compare(token.GEQ, input, integer(0)), input, integer(0))
	}
	return choose(compare(token.LSS, addr, integer(0)), zero(t), input)
}

func sameAddress(a, b expr) expr {
	baseOffset := func(e expr) (expr, int64) {
		if sum, ok := e.(*symbolic.BinaryOperation); ok && sum.Operator == symbolic.ADD {
			if n, ok := intValue(sum.Right); ok {
				return sum.Left, n
			}
		}
		return e, 0
	}

	x, i := baseOffset(a)
	y, j := baseOffset(b)
	if x == y {
		return symbolic.NewBoolConstant(i == j)
	}
	return compare(token.EQL, a, b)
}

func (s *Interpreter) loadScalar(addr expr, t symbolic.ExpressionType, pointer bool) runtimeValue {
	v := s.Heap.GetFieldValue(symbolic.NewRef(addr), 0, t).(*symbolic.ArraySelect)
	return scalar(readCell(v.Array, addr, t, pointer))
}

func (s *Interpreter) load(addr expr, t types.Type) runtimeValue {
	switch u := t.Underlying().(type) {
	case *types.Struct:
		parts := make([]runtimeValue, u.NumFields())
		for i := range parts {
			parts[i] = s.load(plus(addr, integer(fieldOffset(u, i))), u.Field(i).Type())
		}
		return runtimeValue{parts: parts}
	case *types.Array:
		parts := make([]runtimeValue, u.Len())
		for i := range parts {
			parts[i] = s.load(plus(addr, integer(int64(i)*cells(u.Elem()))), u.Elem())
		}
		return runtimeValue{parts: parts}
	case *types.Slice:
		parts := make([]runtimeValue, 3)
		for i := range parts {
			parts[i] = s.loadScalar(plus(addr, integer(int64(i))), symbolic.IntType, i == 0)
		}
		data, length, capacity := parts[0].scalar, parts[1].scalar, parts[2].scalar
		valid := both(compare(token.GEQ, length, integer(0)), compare(token.LEQ, length, capacity))
		valid = both(valid, choose(nonNil(data), symbolic.NewBoolConstant(true), compare(token.EQL, capacity, integer(0))))
		s.PathCondition = both(s.PathCondition, valid)
		return runtimeValue{parts: parts}
	default:
		kind, _ := convertType(t)
		_, pointer := t.Underlying().(*types.Pointer)
		return s.loadScalar(addr, kind, pointer)
	}
}

func (s *Interpreter) store(addr expr, v runtimeValue) int64 {
	if v.scalar != nil {
		s.Heap.AssignField(symbolic.NewRef(addr), 0, v.scalar)
		return 1
	}

	var size int64
	for _, part := range v.parts {
		size += s.store(plus(addr, integer(size)), part)
	}
	return max(1, size)
}

func (s *Interpreter) dereference(i *ssa.UnOp) []Interpreter {
	addr := s.resolveExpression(i.X)
	return s.checked(nonNil(addr), "nil pointer dereference", func(s *Interpreter) []Interpreter {
		return s.finish(i, s.load(addr, i.Type()))
	})
}

func (s *Interpreter) sliceHeader(x ssa.Value) runtimeValue {
	if ptr, ok := x.Type().Underlying().(*types.Pointer); ok {
		a := ptr.Elem().Underlying().(*types.Array)
		return sliceValue(s.resolveExpression(x), integer(a.Len()), integer(a.Len()))
	}
	return s.value(x)
}

func (s *Interpreter) indexAddr(i *ssa.IndexAddr) []Interpreter {
	h := s.sliceHeader(i.X).parts
	index := s.resolveExpression(i.Index)
	valid := both(nonNil(h[0].scalar), both(compare(token.GEQ, index, integer(0)), compare(token.LSS, index, h[1].scalar)))
	return s.checked(valid, "index out of range or nil array pointer", func(s *Interpreter) []Interpreter {
		stride := cells(i.Type().Underlying().(*types.Pointer).Elem())
		return s.finish(i, scalar(plus(h[0].scalar, times(index, integer(stride)))))
	})
}

func (s *Interpreter) slice(i *ssa.Slice) []Interpreter {
	h := s.sliceHeader(i.X).parts
	if len(h) != 3 {
		return s.unsupported(i)
	}

	low, high, limit := integer(0), h[1].scalar, h[2].scalar
	if i.Low != nil {
		low = s.resolveExpression(i.Low)
	}

	if i.High != nil {
		high = s.resolveExpression(i.High)
	}
	if i.Max != nil {
		limit = s.resolveExpression(i.Max)
	}

	valid := both(compare(token.GEQ, low, integer(0)), both(compare(token.LEQ, low, high), both(compare(token.LEQ, high, limit), compare(token.LEQ, limit, h[2].scalar))))
	if _, ok := i.X.Type().Underlying().(*types.Pointer); ok {
		valid = both(valid, nonNil(h[0].scalar))
	}
	return s.checked(valid, "slice bounds out of range", func(s *Interpreter) []Interpreter {
		elem := i.Type().Underlying().(*types.Slice).Elem()
		data := plus(h[0].scalar, times(low, integer(cells(elem))))
		// An empty suffix of a non-nil slice is still non-nil.
		data = choose(compare(token.EQL, low, h[2].scalar), h[0].scalar, data)
		return s.finish(i, sliceValue(data, makeBinaryExpression(token.SUB, high, low), makeBinaryExpression(token.SUB, limit, low)))
	})
}

func newFrame(f *ssa.Function) CallStackFrame {
	return CallStackFrame{Function: f, LocalMemory: make(map[string]runtimeValue), Block: f.Blocks[0], BlockVisits: map[int]int{0: 1}}
}

func (s *Interpreter) call(i *ssa.Call) []Interpreter {
	c := i.Common()
	if builtin, ok := c.Value.(*ssa.Builtin); ok {
		switch builtin.Name() {
		case "len", "cap":
			h := s.sliceHeader(c.Args[0]).parts
			index := 1
			if builtin.Name() == "cap" {
				index = 2
			}
			if len(h) != 3 {
				return s.unsupported(i)
			}
			return s.finish(i, h[index])
		case "ssa:wrapnilchk":
			ptr := s.value(c.Args[0])
			return s.checked(nonNil(ptr.scalar), "value method called on nil pointer", func(s *Interpreter) []Interpreter {
				return s.finish(i, ptr)
			})
		case "append":
			return s.appendSlice(i)
		}
		return s.unsupported(i)
	}
	callee := c.StaticCallee()
	var args []runtimeValue
	if c.IsInvoke() {
		receiver := s.value(c.Value)
		if receiver.dynamic == nil {
			s.Status, s.Message = StatusPanic, "method call on nil interface"
			return []Interpreter{*s}
		}
		callee = s.Analyser.Package.Prog.LookupMethod(receiver.dynamic, c.Method.Pkg(), c.Method.Name())
		args = append(args, receiver.parts[0])
	}
	if callee == nil || len(callee.Blocks) == 0 {
		return s.unsupported(i)
	}
	for _, arg := range c.Args {
		v := s.value(arg)
		if !v.valid() {
			return s.unsupported(i)
		}
		args = append(args, v)
	}
	depth := 0
	for _, f := range s.CallStack {
		if f.Function == callee {
			depth++
		}
	}
	if depth >= maxRecursiveCalls {
		s.Status, s.Message = StatusOutOfBudget, "call depth limit reached"
		return []Interpreter{*s}
	}
	frame := newFrame(callee)
	for k, arg := range args {
		frame.LocalMemory[callee.Params[k].Name()] = arg
	}
	s.CallStack = append(s.CallStack, frame)
	return []Interpreter{*s}
}

func (s *Interpreter) appendSlice(i *ssa.Call) []Interpreter {
	dst, src := s.value(i.Call.Args[0]).parts, s.value(i.Call.Args[1]).parts
	if len(dst) != 3 || len(src) != 3 {
		return s.unsupported(i)
	}

	old, ok := intValue(dst[1].scalar)
	count, known := intValue(src[1].scalar)
	cap, knownCap := intValue(dst[2].scalar)
	if !ok || !known || !knownCap {
		return s.unsupported(i)
	}

	elem := i.Type().Underlying().(*types.Slice).Elem()
	stride := cells(elem)
	read := func(base expr, n int64) runtimeValue { return s.load(plus(base, integer(n*stride)), elem) }
	data := dst[0].scalar
	values := make([]runtimeValue, count)
	for k := range values {
		values[k] = read(src[0].scalar, int64(k))
	}

	if old+count > cap {
		cap = max(old+count, 2*cap)
		data = s.allocate(integer(cap * stride))
		for j := int64(0); j < old; j++ {
			s.store(plus(data, integer(j*stride)), read(dst[0].scalar, j))
		}
	}

	for k, v := range values {
		s.store(plus(data, integer((old+int64(k))*stride)), v)
	}
	return s.finish(i, sliceValue(data, integer(old+count), integer(cap)))
}
