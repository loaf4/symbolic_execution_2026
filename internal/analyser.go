package internal

import (
	"container/heap"
	"fmt"
	"go/token"
	"go/types"
	"time"

	"github.com/ebukreev/go-z3/z3"
	"golang.org/x/tools/go/ssa"
	"symbolic-execution-course/internal/memory"
	ssabuilder "symbolic-execution-course/internal/ssa"
	"symbolic-execution-course/internal/symbolic"
	"symbolic-execution-course/internal/translator"
)

const maxSteps = 10000
const solverTimeoutMs = 5000

type Analyser struct {
	Package      *ssa.Package
	StatesQueue  PriorityQueue
	PathSelector PathSelector
	Results      []Interpreter
	Z3Translator *translator.Z3Translator
}

func Analyse(source string, functionName string) []Interpreter {
	return analyse(source, functionName, 0)
}

func analyse(source string, functionName string, budget time.Duration) []Interpreter {
	started := time.Now()
	builder := ssabuilder.NewBuilder()
	function, err := builder.ParseAndBuildSSA(source, functionName)
	if err != nil {
		fmt.Println("analysis failed:", err)
		return nil
	}

	analyser := &Analyser{
		Package:      function.Pkg,
		PathSelector: &DfsPathSelector{},
		Z3Translator: translator.NewZ3Translator(),
	}
	if budget > 0 {
		analyser.PathSelector = &BfsPathSelector{}
	}
	ctx := analyser.Z3Translator.GetContext().(*z3.Context)
	ctx.Config().SetUint("timeout", solverTimeoutMs)

	heap.Init(&analyser.StatesQueue)
	for _, state := range analyser.initialStates(function) {
		analyser.addState(state)
		if budget > 0 {
			for _, param := range function.Params {
				kind, ok := convertType(param.Type())
				if ok && kind == symbolic.FloatType {
					seed := state.copyState()
					seed.PathCondition = both(seed.PathCondition, compare(token.EQL, seed.resolveExpression(param), symbolic.NewFloatConstant(1)))
					seed.frame().LocalMemory[param.Name()] = scalar(symbolic.NewFloatConstant(1))
					analyser.addState(seed)
					break
				}
			}
		}
	}

	steps := 0
	for analyser.StatesQueue.Len() > 0 && steps < maxSteps && (budget == 0 || time.Since(started) < budget) {
		state := heap.Pop(&analyser.StatesQueue).(*Item).value
		frame := state.frame()
		instr := frame.Block.Instrs[frame.InstrIndex]

		newStates := state.interpretDynamically(instr)
		steps++

		for _, newState := range newStates {
			if newState.Status != "" {
				// Путь закончился, сохраняем результат
				analyser.Results = append(analyser.Results, newState)
			} else {
				analyser.addState(newState)
			}
		}
	}

	for analyser.StatesQueue.Len() > 0 {
		state := heap.Pop(&analyser.StatesQueue).(*Item).value
		state.Status = StatusOutOfBudget
		analyser.Results = append(analyser.Results, state)
	}

	return analyser.Results
}

func (a *Analyser) initialStates(f *ssa.Function) []Interpreter {
	h := memory.NewSymbolicMemory()
	states := []Interpreter{{CallStack: []CallStackFrame{newFrame(f)}, Analyser: a, Heap: &h, nextAddress: integer(0), PathCondition: symbolic.NewBoolConstant(true)}}
	for _, p := range f.Params {
		iface, ok := p.Type().Underlying().(*types.Interface)
		if !ok {
			for j := range states {
				s := &states[j]
				s.frame().LocalMemory[p.Name()] = s.input(p.Name(), p.Type())
			}
			continue
		}

		var alternatives []Interpreter
		tag := symbolic.NewSymbolicVariable(p.Name()+".type", symbolic.IntType)
		scope := a.Package.Pkg.Scope()
		for _, state := range states {
			add := func(t types.Type, id int64) {
				s := state.copyState()
				s.PathCondition = both(s.PathCondition, compare(token.EQL, tag, integer(id)))
				v := scalar(integer(id))
				if t != nil {
					v.dynamic = t
					v.parts = []runtimeValue{s.input(p.Name()+"."+t.String(), t)}
				}
				s.frame().LocalMemory[p.Name()] = v
				alternatives = append(alternatives, s)
			}
			add(nil, 0)
			id := int64(1)
			for _, name := range scope.Names() {
				obj, ok := scope.Lookup(name).(*types.TypeName)
				if !ok {
					continue
				}
				if _, abstract := obj.Type().Underlying().(*types.Interface); abstract {
					continue
				}
				for _, t := range []types.Type{obj.Type(), types.NewPointer(obj.Type())} {
					if types.Implements(t, iface) {
						add(t, id)
						id++
					}
				}
			}
		}
		states = alternatives
	}
	return states
}

func (s *Interpreter) input(name string, t types.Type) runtimeValue {
	if kind, ok := convertType(t); ok {
		return scalar(symbolic.NewSymbolicVariable(name, kind))
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		addr := symbolic.NewSymbolicVariable(name, symbolic.IntType)
		s.PathCondition = both(s.PathCondition, compare(token.GEQ, addr, integer(0)))
		return scalar(addr)
	case *types.Slice:
		data := symbolic.NewSymbolicVariable(name+".data", symbolic.IntType)
		length := symbolic.NewSymbolicVariable(name+".len", symbolic.IntType)
		cap := symbolic.NewSymbolicVariable(name+".cap", symbolic.IntType)
		valid := both(compare(token.GEQ, data, integer(0)), both(compare(token.GEQ, length, integer(0)), compare(token.GEQ, cap, length)))
		nilOK := symbolic.NewLogicalOperation([]expr{nonNil(data), compare(token.EQL, cap, integer(0))}, symbolic.OR)
		s.PathCondition = both(s.PathCondition, both(valid, nilOK))
		return sliceValue(data, length, cap)
	case *types.Struct:
		parts := make([]runtimeValue, u.NumFields())
		for i := range parts {
			field := u.Field(i)
			parts[i] = s.input(name+"."+field.Name(), field.Type())
		}
		return runtimeValue{parts: parts}
	case *types.Array:
		parts := make([]runtimeValue, u.Len())
		for i := range parts {
			parts[i] = s.input(fmt.Sprintf("%s[%d]", name, i), u.Elem())
		}
		return runtimeValue{parts: parts}
	}
	return runtimeValue{}
}

func (analyser *Analyser) addState(state Interpreter) {
	item := &Item{
		value:    state,
		priority: analyser.PathSelector.CalculatePriority(state),
	}
	heap.Push(&analyser.StatesQueue, item)
}

func (analyser *Analyser) isSatisfiable(pathCondition symbolic.SymbolicExpression) (bool, error) {
	z3Expr, err := analyser.Z3Translator.TranslateExpression(pathCondition)
	if err != nil {
		return false, err
	}
	ctx := analyser.Z3Translator.GetContext().(*z3.Context)
	solver := z3.NewSolver(ctx)
	solver.Assert(z3Expr.(z3.Bool))
	return solver.Check()
}
