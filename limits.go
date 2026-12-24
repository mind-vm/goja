package goja

import (
	"fmt"
	"math"
	"math/big"
	"reflect"
	"runtime/metrics"
	"sync/atomic"
	"time"
	"unsafe"
)

// This file holds what this fork adds to goja: limits that hold for scripts
// nobody vouches for, in a process they share with others.
//
// Memory. Go cannot say which goroutine allocated, but it counts what the whole
// process allocates. That count is only the trigger: once the process has
// allocated enough for this Runtime to be over its limit, the values the Runtime
// can still reach are measured, and only that measure decides. So an allocation
// nobody thought of cannot be missed, and what other Runtimes do costs a
// measurement at most, never a wrong verdict.
//
// Three rules make it hold, and limits_lint_test.go enforces the first:
//   - every loop of a built-in ticks, since no instruction of the VM runs
//     meanwhile and neither a limit nor Interrupt would be noticed;
//   - an allocation whose size a script chooses is reserved before it is made;
//   - every recursion in Go is counted, because a goroutine that outgrows its
//     stack ends the process and cannot be recovered.

// MemoryLimitError is the value of the InterruptedError a script ends with
// when it holds more memory than SetMemoryLimit allows. Like any interrupt it
// cannot be caught by the script.
type MemoryLimitError struct {
	Limit int64
}

func (e *MemoryLimitError) Error() string {
	return fmt.Sprintf("memory limit of %d MB exceeded", e.Limit>>20)
}

const (
	// tickStep is how much work, in estimated bytes, passes between two checks.
	tickStep = 1 << 16
	// loopTick is what one round of a loop counts for.
	loopTick = 32
	// loopHold is the same for a round that adds to what is being built.
	loopHold = 24
	// entryHold is for a round that adds a property or an entry of a Map.
	entryHold = 128
	// vmTick is what a hundred instructions of the VM count for.
	vmTick = tickStep / 16

	// DefaultMaxNativeDepth is how deep built-ins may call each other, see
	// SetMaxNativeDepth. Far less than the stack would hold, because the time Go
	// takes to unwind nested panics grows with the square of the depth: half a
	// second at this one, several at twice as much.
	DefaultMaxNativeDepth = 1500
	// maxPrototypeChain bounds the recursion of a property lookup.
	maxPrototypeChain = 200
	maxRelinks        = 500_000

	// maxLimitedBigInt is the size of a BigInt in bits under a memory limit.
	maxLimitedBigInt = 1 << 20
)

type limits struct {
	work int // since the last check

	memory     int64 // 0 is no limit
	live       int64 // as last measured
	measuredAt int64 // allocations of the process at that time
	measures   int   // for tests

	// held is what the running built-ins have made and not handed to the script
	// yet, by their own count: the measurement cannot see it.
	held int

	depth, maxDepth int

	relinks int

	regexp time.Duration

	sample [1]metrics.Sample
}

// SetMemoryLimit bounds the memory the values of this Runtime take, in bytes.
// A script that goes over it ends with an *InterruptedError that wraps a
// *MemoryLimitError. Zero, the default, sets no limit.
//
// What counts is what the script can still reach, as an estimate, and not what
// it has used in passing. The process needs more than the limit: garbage that
// is not collected yet is at most about as much again, and Go's collector lets
// the heap grow on top of that. Values of the host that a script merely refers
// to are not counted.
//
// It may only be called when the Runtime is not running.
func (r *Runtime) SetMemoryLimit(bytes int64) {
	r.lim.memory = max(bytes, 0)
	if r.lim.memory > 0 {
		// Not measured now, which would cost every short script more than all of
		// its own work; taking it for full makes the first real check measure.
		r.lim.live = r.lim.memory
		r.lim.measuredAt = r.processAllocs()
	}
}

// MemoryUsage measures the memory the values of this Runtime take, in bytes. It
// visits all of them. It may only be called when the Runtime is not running or
// from a function it called.
func (r *Runtime) MemoryUsage() int64 {
	m := meter{seen: make(map[unsafe.Pointer]struct{})}
	m.runtime(r)
	return m.bytes
}

// SetMaxNativeDepth bounds how deep built-in functions may be nested, for
// example an array in an array in an array given to JSON.stringify, or a
// callback of map() that calls map(). Beyond it a *StackOverflowError ends the
// script. Without a bound the goroutine's stack overflows, which ends the whole
// process. The default is DefaultMaxNativeDepth.
func (r *Runtime) SetMaxNativeDepth(depth int) {
	r.lim.maxDepth = depth
}

// SetRegexpMatchTimeout bounds the time a regular expression may search for one
// match. Beyond it a RangeError is thrown. Interrupt has no effect during a
// search, and one that backtracks may take years, so a Runtime that is to be
// interrupted needs this too. Zero, the default, leaves it to
// regexp2.DefaultMatchTimeout. It affects the expressions made after the call.
func (r *Runtime) SetRegexpMatchTimeout(d time.Duration) {
	r.lim.regexp = max(d, 0)
}

// timedPattern is p with the timeout of this Runtime. The compiled expression
// may be shared with others through a Program, so it is copied, not changed;
// the copy shares everything else.
func (r *Runtime) timedPattern(p *regexpPattern) *regexpPattern {
	if p.regexp2Wrapper == nil {
		return p
	}
	c := *p
	c.regexp2Wrapper = &regexp2Wrapper{rx: p.regexp2Wrapper.rx, r: r}
	if d := r.lim.regexp; d != 0 && c.regexp2Wrapper.rx.MatchTimeout != d {
		rx := *p.regexp2Wrapper.rx
		rx.MatchTimeout = d
		c.regexp2Wrapper.rx = &rx
	}
	return &c
}

// maxRegexpNesting bounds the recursion of the compiler of regexp2.
const maxRegexpNesting = 1000

func regexpTooDeep(src string) bool {
	depth := 0
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++
		case '(', '[':
			if depth++; depth > maxRegexpNesting {
				return true
			}
		case ')', ']':
			depth = max(depth-1, 0)
		}
	}
	return false
}

// enter is called by whatever recurses in Go, with a deferred leave.
func (r *Runtime) enter() {
	if r.lim.depth++; r.lim.depth > r.lim.maxDepth {
		r.lim.depth-- // the caller's leave is not deferred yet
		ex := &StackOverflowError{}
		ex.stack = r.vm.captureStack(nil, 0)
		panic(ex)
	}
}

func (r *Runtime) leave1() { r.lim.depth-- }

// tick counts n bytes of work, roughly. It is cheap enough for every round of
// every loop.
func (r *Runtime) tick(n int) {
	if r == nil {
		return // an object made in Go that no Runtime has seen yet
	}
	if r.lim.work += n; r.lim.work >= tickStep || r.lim.work < 0 {
		r.checkLimits()
	}
}

// hold is tick for n bytes that a built-in keeps until it returns.
func (r *Runtime) hold(n int) {
	if r == nil {
		return
	}
	r.lim.held += n
	r.tick(n)
}

func (r *Runtime) checkLimits() {
	r.lim.work = 0
	if atomic.LoadUint32(&r.vm.interrupted) != 0 {
		r.vm.panicInterrupted()
	}
	if r.lim.memory > 0 {
		r.checkMemory(0)
	}
}

// reserve is called before an allocation of n elements of the given size when
// a script chooses n.
func (r *Runtime) reserve(n, size int) {
	if n <= 0 {
		return
	}
	if n > math.MaxInt/size {
		n, size = math.MaxInt, 1
	}
	n *= size
	if r.lim.memory > 0 && n >= tickStep {
		r.checkMemory(int64(n))
	}
	r.hold(n)
}

// checkMemory ends the script if its values and extra bytes more are over the
// limit. It measures only when they can be.
func (r *Runtime) checkMemory(extra int64) {
	l := &r.lim
	extra += int64(l.held)
	if extra <= l.memory {
		since := r.processAllocs() - l.measuredAt
		// Close to the limit a measurement for every few bytes would take all the
		// time there is, so an eighth over it goes unnoticed.
		if l.live+since+extra <= l.memory || l.live+extra <= l.memory && since < l.memory/8 {
			return
		}
		l.measures++
		l.live = r.MemoryUsage()
		l.measuredAt = r.processAllocs()
		if l.live+extra <= l.memory {
			return
		}
	}
	ex := &InterruptedError{iface: &MemoryLimitError{Limit: l.memory}}
	ex.stack = r.vm.captureStack(nil, 0)
	panic(ex)
}

func (r *Runtime) processAllocs() int64 {
	s := &r.lim.sample
	s[0].Name = "/gc/heap/allocs:bytes"
	metrics.Read(s[:])
	return int64(s[0].Value.Uint64())
}

// reserveValues is reserve for the values of an array that exists already: a
// measurement sees them from the next one on.
func (r *Runtime) reserveValues(n int) {
	if r.lim.memory > 0 && n*16 >= tickStep {
		r.checkMemory(int64(n) * 16)
	}
	r.tick(min(n*16, tickStep))
}

// reserveString is reserve for a string of n UTF-16 units.
func (r *Runtime) reserveString(n int) { r.reserve(n, 2) }

// checkedString is s, unless s could never be written out within the limit. A
// concatenation is only linked at first and costs nothing: s += s sixty times
// is a string longer than any memory, and it would be built inside a method of
// String, which has no Runtime to ask.
func (r *Runtime) checkedString(s String) String {
	if n := s.Length(); n >= tickStep {
		if r.lim.memory > 0 && int64(n) > r.lim.memory {
			r.checkMemory(int64(n))
		}
		r.tick(tickStep / 4)
	}
	return s
}

// tickResult counts what a native function returned.
func (r *Runtime) tickResult(v Value) {
	switch v := v.(type) {
	case *Object:
		if a, ok := v.self.(*arrayObject); ok {
			r.tick(min(len(a.values), tickStep/16) * 16)
			return
		}
	case String:
		r.tick(min(v.Length(), tickStep))
		return
	}
	r.tick(loopTick)
}

// keeps names the values a built-in function holds in its closure, where a
// measurement cannot look.
func (r *Runtime) keeps(fn *Object, refs ...any) *Object {
	switch f := fn.self.(type) {
	case *nativeFuncObject:
		f.refs = refs
	case *boundFuncObject:
		f.refs = refs
	}
	return fn
}

// checkBigInt refuses a number whose size would make a single operation take
// longer than any limit on time. V8 has such a bound too, a larger one.
func (r *Runtime) checkBigInt(bits float64) {
	if r.lim.memory > 0 && bits > maxLimitedBigInt {
		panic(rangeError("Maximum BigInt size exceeded"))
	}
	r.tick(int(min(bits/8, tickStep)))
}

func (r *Runtime) factor(x, y *valueBigInt) *big.Int {
	r.checkBigInt(float64((*big.Int)(x).BitLen()) + float64((*big.Int)(y).BitLen()))
	return (*big.Int)(x)
}

func (r *Runtime) base(x, y *valueBigInt) *big.Int {
	if n := (*big.Int)(x).BitLen(); n > 1 {
		f, _ := new(big.Float).SetInt((*big.Int)(y)).Float64()
		r.checkBigInt(float64(n-1) * f)
	}
	return (*big.Int)(x)
}

// shifted checks x << n, or x >> -n.
func (r *Runtime) shifted(x, n *big.Int) *big.Int {
	if x.Sign() != 0 && n.Sign() > 0 && n.IsInt64() {
		r.checkBigInt(float64(x.BitLen()) + float64(n.Int64()))
	}
	return x
}

// countRelink bounds how long a prototype chain can get by hanging objects
// that are prototypes already under new ones: from there nobody can tell how
// long the chain below is.
func (r *Runtime) countRelink() {
	if r.lim.relinks++; r.lim.relinks > maxRelinks {
		panic(rangeError("Too many prototypes were changed"))
	}
}

// checkPrototype refuses a chain that a lookup would have to follow too deep.
func (r *Runtime) checkPrototype(proto *Object) {
	for n := 0; proto != nil; n++ {
		if n > maxPrototypeChain {
			panic(rangeError("Prototype chain is too long"))
		}
		if _, ok := proto.self.(*proxyObject); ok {
			return // counted when it is used
		}
		proto = proto.self.proto()
	}
}

// meter adds up what can be reached. It follows the structures by reflection:
// slower than methods on every type, but a field that goja adds one day is
// counted without anybody thinking of it. It keeps its own stack, since the
// values may be nested deeper than Go's allows.
type meter struct {
	bytes int64
	seen  map[unsafe.Pointer]struct{}
	todo  []reflect.Value
}

// Shared by all Runtimes, or the host's.
var notMetered = map[reflect.Type]bool{
	reflect.TypeOf((*Runtime)(nil)):             true,
	reflect.TypeOf((*Program)(nil)):             true,
	reflect.TypeOf((*tinyClass)(nil)):           true,
	reflect.TypeOf((*objectTemplate)(nil)):      true,
	reflect.TypeOf((*reflectFieldsInfo)(nil)):   true,
	reflect.TypeOf(reflect.Value{}):             true,
	reflect.TypeOf((*reflect.Type)(nil)).Elem(): true,
}

// mapBytes is what a Go map of n entries takes: a header, and room in groups of
// eight that are at most seven eighths full and double when they grow.
func mapBytes(n int, entry int64) int64 {
	const header = 48
	if n == 0 {
		return header
	}
	slots := 8
	for slots*7/8 < n && !(slots == 8 && n == 8) {
		slots *= 2
	}
	return header + int64(slots)*(entry+1)
}

func (m *meter) runtime(r *Runtime) {
	vm := r.vm
	for _, root := range []any{
		r.globalObject, &r.global, r.symbolRegistry, r.jobRefs, r.runningRefs,
		vm.stack, vm.stash, vm.privEnv, vm.callStack, vm.iterStack, vm.refStack, vm.tryStack, vm.newTarget, vm.result, vm.curAsyncRunner,
	} {
		m.add(reflect.ValueOf(root))
	}
	for n := len(m.todo); n > 0; n = len(m.todo) {
		v := m.todo[n-1]
		m.todo[n-1] = reflect.Value{}
		m.todo = m.todo[:n-1]
		m.visit(v)
	}
}

func (m *meter) add(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice:
		if v.IsNil() {
			return
		}
	case reflect.String:
		m.text(v)
		return
	case reflect.Struct, reflect.Array:
	default:
		return
	}
	m.todo = append(m.todo, v)
}

// first reports whether p is new.
func (m *meter) first(p unsafe.Pointer) bool {
	if _, ok := m.seen[p]; ok {
		return false
	}
	m.seen[p] = struct{}{}
	return true
}

func (m *meter) text(v reflect.Value) {
	n := v.Len()
	// Parts of one string share its bytes. The part is counted, not the whole,
	// which it keeps alive; ropes and slices are copied often enough.
	if n > 16 && !m.first(unsafe.Pointer(unsafe.StringData(v.String()))) {
		return
	}
	m.bytes += int64(n)
}

func (m *meter) visit(v reflect.Value) {
	t := v.Type()
	if notMetered[t] {
		return
	}
	switch v.Kind() {
	case reflect.Interface:
		e := v.Elem()
		// A pointer is stored in the interface, anything else beside it.
		if e.Kind() != reflect.Pointer && e.Kind() != reflect.Map && e.Kind() != reflect.Func {
			m.bytes += int64(e.Type().Size())
		}
		m.add(e)
	case reflect.Pointer:
		if m.first(v.UnsafePointer()) {
			m.bytes += int64(t.Elem().Size())
			m.add(v.Elem())
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			m.add(v.Field(i))
		}
	case reflect.Array:
		if holdsPointers(t.Elem()) {
			for i := 0; i < v.Len(); i++ {
				m.add(v.Index(i))
			}
		}
	case reflect.Slice:
		if v.Cap() == 0 || !m.first(v.UnsafePointer()) {
			return
		}
		m.bytes += int64(v.Cap()) * int64(t.Elem().Size())
		if holdsPointers(t.Elem()) {
			for i := 0; i < v.Len(); i++ {
				m.add(v.Index(i))
			}
		}
	case reflect.Map:
		if !m.first(v.UnsafePointer()) {
			return
		}
		m.bytes += mapBytes(v.Len(), int64(t.Key().Size()+t.Elem().Size()))
		for it := v.MapRange(); it.Next(); {
			m.add(it.Key())
			m.add(it.Value())
		}
	}
}

func holdsPointers(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.String, reflect.Struct, reflect.Array:
		return true
	}
	return false
}

func clampInt[T int | int64 | uint32](n T) int { return int(min(int64(n), math.MaxInt32)) }
