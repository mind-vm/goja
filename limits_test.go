package goja

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func heapInUse() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// The limit is only as good as the measurement behind it.
func TestMemoryUsageIsCloseToTheHeap(t *testing.T) {
	for name, js := range map[string]string{
		"objects":        `var x=[]; for(var i=0;i<1e5;i++) x.push({a:i,b:"n"+i,c:[i]})`,
		"numbers":        `var x=[]; for(var i=0;i<1e6;i++) x.push(i+0.5)`,
		"ascii":          `var x=[]; for(var i=0;i<1e5;i++) x.push(("text number "+i+" and some more of it").toUpperCase())`,
		"unicode":        `var x=[]; for(var i=0;i<1e5;i++) x.push(("täxt nümber "+i+" and some more of it").toUpperCase())`,
		"ropes":          `var x=[]; for(var i=0;i<1e5;i++) x.push("a prefix that is shared by all of them "+i)`,
		"Map":            `var x=new Map(); for(var i=0;i<2e5;i++) x.set("k"+i,i)`,
		"Set":            `var x=new Set(); for(var i=0;i<2e5;i++) x.add(i)`,
		"big object":     `var x={}; for(var i=0;i<2e5;i++) x["k"+i]=i`,
		"index keys":     `var x={}; for(var i=0;i<2e5;i++) x[i]=i`,
		"closures":       `var x=[]; for(let i=0;i<1e5;i++) x.push(()=>i)`,
		"classes":        `class P{#a=1; b=2; m(){return this.#a}} var x=[]; for(var i=0;i<1e5;i++) x.push(new P())`,
		"typed arrays":   `var x=[]; for(var i=0;i<100;i++) x.push(new Float64Array(5e4))`,
		"small buffers":  `var x=[]; for(var i=0;i<3e4;i++) x.push(new Uint8Array(100))`,
		"dates":          `var x=[]; for(var i=0;i<1e5;i++) x.push(new Date(i))`,
		"nested arrays":  `var x=[]; for(var i=0;i<1e5;i++) x=[x,i]`,
		"split":          `var x="some,words,and,more,".repeat(5e4).split(",")`,
		"parsed":         `var x=JSON.parse("["+'{"id":1,"name":"abc","tags":["x","y"]},'.repeat(5e4)+"0]")`,
		"promises":       `var x=[]; for(var i=0;i<3e4;i++) x.push(new Promise(()=>0).then(()=>i))`,
		"generators":     `function* g(a){yield a} var x=[]; for(var i=0;i<2e4;i++){var it=g(i); it.next(); x.push(it)}`,
		"async waiting":  `var p=new Promise(()=>0); async function f(i){var a=[i]; await p; return a} var x=[]; for(var i=0;i<2e4;i++) x.push(f(i))`,
		"bound":          `var x=[]; for(var i=0;i<5e4;i++) x.push(Math.max.bind(null,i,[i]))`,
		"errors":         `var x=[]; for(var i=0;i<3e4;i++) x.push(new Error("e"+i))`,
		"regexp":         `var x=[]; for(var i=0;i<2000;i++) x.push(new RegExp("a(b|c)*"+i))`,
		"regexp literal": `var x=[]; for(var i=0;i<5e4;i++) x.push(/a(b|c)*/)`,
		"BigInt":         `var x=[]; for(var i=0n;i<1000n;i++) x.push((1n<<100000n)+i)`,
		"matches":        `var x=[..."a1b2c3".repeat(1e4).matchAll(/([a-z])(\d)/g)]`,
		"sparse":         `var x=[]; for(var i=0;i<1e5;i++) x[i*1000]=i`,
		"proxies":        `var x=[]; for(var i=0;i<5e4;i++) x.push(new Proxy({i},{}))`,
		"symbols":        `var x={}; for(var i=0;i<5e4;i++) x[Symbol(i)]=i`,
	} {
		t.Run(name, func(t *testing.T) {
			r := New()
			heap, own := heapInUse(), r.MemoryUsage()
			if _, err := r.RunString(js + "; 0"); err != nil {
				t.Fatal(err)
			}
			heap, own = heapInUse()-heap, r.MemoryUsage()-own
			ratio := float64(own) / float64(heap)
			t.Logf("heap %5.1f MB, measured %5.1f MB, ratio %.2f", float64(heap)/(1<<20), float64(own)/(1<<20), ratio)
			if ratio < 0.5 || ratio > 2 {
				t.Errorf("measured %d of %d bytes", own, heap)
			}
			runtime.KeepAlive(r)
		})
	}
}

// Ordinary work has to fit, garbage included: the third script makes
// six hundred megabytes of it.
func TestHonestScriptsRunUnderALimit(t *testing.T) {
	for _, tc := range []struct{ js, want string }{
		{`var s=0; for(var i=0;i<3e5;i++){ var o={a:i,b:[i,i]}; s+=o.b.length } s`, "600000"},
		{`var o=JSON.parse(JSON.stringify(Array.from({length:3e4},(x,i)=>({id:i,name:"n"+i})))); o.filter(x=>x.id%2).length`, "15000"},
		{`var n=0; for(var i=0;i<200;i++){ var s="x".repeat(1e6)+i; n+=s.toUpperCase().length } n`, "200000490"},
		{`[...Array(2e5).keys()].sort((a,b)=>b-a).slice(0,3).join()`, "199999,199998,199997"},
		{`"line of text\n".repeat(1e5).split("\n").map(l=>l.replace(/t(e)xt/,"$1")).filter(Boolean).length`, "100000"},
		{`function fib(n){return n<2?n:fib(n-1)+fib(n-2)} fib(22)`, "17711"},
		{`var t=null; for(var i=0;i<2000;i++) t={next:t}; function d(x){return x?1+d(x.next):0} d(t)`, "2000"},
		{`var deep=1; for(var i=0;i<900;i++) deep=[deep]; JSON.stringify(deep).length`, "1801"},
		{`var m=new Map(Array.from({length:5e4},(x,i)=>["k"+i,i])); [...m.values()].reduce((a,b)=>a+b)`, "1249975000"},
	} {
		r := New()
		r.SetMemoryLimit(64 << 20)
		if v, err := r.RunString(tc.js); err != nil || v.String() != tc.want {
			t.Errorf("%s\n = %v, %v; want %s", tc.js, v, err, tc.want)
		}
	}
}

// What others do in the process must not end a script, however much it is.
func TestNeighboursDoNotCount(t *testing.T) {
	stop := time.Now().Add(2 * time.Second)
	var wg sync.WaitGroup
	var hogs, honest atomic.Int64
	for range 3 {
		wg.Go(func() {
			for time.Now().Before(stop) {
				r := New()
				r.SetMemoryLimit(32 << 20)
				_, err := r.RunString(`var a=[]; for(;;) a.push({x:"y".repeat(100)+a.length})`)
				var mem *MemoryLimitError
				if !errors.As(err, &mem) || mem.Limit != 32<<20 {
					t.Errorf("a script without end: %v", err)
				}
				hogs.Add(1)
			}
		})
	}
	for range 6 {
		wg.Go(func() {
			for time.Now().Before(stop) {
				r := New()
				r.SetMemoryLimit(4 << 20)
				v, err := r.RunString(`var o={}; for(var i=0;i<2000;i++) o["k"+i]={v:i}; var n=0; for(var j=0;j<50;j++) n+=Object.keys(o).map(k=>o[k].v).reduce((a,b)=>a+b); n`)
				if err != nil || v.ToInteger() != 99950000 {
					t.Errorf("an honest script: %v, %v", v, err)
				}
				honest.Add(1)
			}
		})
	}
	wg.Wait()
	t.Logf("%d scripts hit the limit beside %d that did not", hogs.Load(), honest.Load())
	if hogs.Load() == 0 || honest.Load() == 0 {
		t.Error("one side did not run")
	}
}

func TestTheScriptCannotCatchTheLimit(t *testing.T) {
	r := New()
	r.SetMemoryLimit(16 << 20)
	_ = r.Set("ran", false)
	_, err := r.RunString(`try { var a=[]; for(;;) a.push([1]) } catch(e) { ran=true } finally { ran=true }`)
	var mem *MemoryLimitError
	if !errors.As(err, &mem) || !strings.Contains(err.Error(), "memory limit of 16 MB exceeded at ") {
		t.Errorf("err = %v", err)
	}
	if r.Get("ran").ToBoolean() {
		t.Error("the script went on after the limit")
	}
}

func TestTooDeepSaysSo(t *testing.T) {
	_, err := New().RunString(`var a=[]; for(var i=0;i<1e5;i++) a=[a]; a.join()`)
	var stack *StackOverflowError
	if !errors.As(err, &stack) || err.Error() != "calls or values are nested too deep at join (native)" {
		t.Errorf("err = %v", err)
	}
}

// A loop of a built-in that does not look at the limits is a hole. This keeps
// the next version of goja from bringing one unnoticed.
func TestEveryLoopOfABuiltinTicks(t *testing.T) {
	// Loops over something small and fixed, or bounded by a string or an array
	// that is in memory already. The last line is loops that must not be left
	// halfway, because they would leave a broken object.
	fine := map[string]bool{}
	for _, n := range strings.Fields(`
		parseInt parseLargeInt init formatStack closeIterators exportToMap exportToArrayOrSlice export next
		decodeHex convertRegexpToUnicode convertRegexpToUtf16 escapeInvalidUtf16 compileRegexp writeEscapedSource writeSubstitution
		add value lastIndex fillSlice indexOf lastIndexOf includes builtin_unescape
		StringFromUTF16 guard idxForName
		_delete setProto fixPropOrder deoptimize`) {
		fine[n] = true
	}
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	loops := 0
	for _, f := range files {
		n := f.Name()
		if strings.HasSuffix(n, "_test.go") || !(strings.HasPrefix(n, "builtin_") && strings.HasSuffix(n, ".go") || n == "array.go" || n == "array_sparse.go" || n == "typedarrays.go" || n == "proxy.go" || n == "string.go" || n == "object.go" || n == "tinyobject.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, n, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				var body *ast.BlockStmt
				switch node := node.(type) {
				case *ast.ForStmt:
					body = node.Body
				case *ast.RangeStmt:
					body = node.Body
				default:
					return true
				}
				loops++
				if len(body.List) > 0 {
					if e, ok := body.List[0].(*ast.ExprStmt); ok {
						if c, ok := e.X.(*ast.CallExpr); ok {
							if s, ok := c.Fun.(*ast.SelectorExpr); ok && (s.Sel.Name == "tick" || s.Sel.Name == "hold") {
								return true
							}
						}
					}
				}
				if !fine[fn.Name.Name] {
					t.Errorf("%s: a loop of %s does not begin with r.tick or r.hold", fset.Position(body.Lbrace), fn.Name.Name)
				}
				return true
			})
		}
	}
	if loops < 200 {
		t.Errorf("only %d loops found", loops)
	}
}

// randomCalls calls every function the language has with receivers and
// arguments it was not made for, and feeds the results back in.
const randomCalls = `
var calls=0, worked=0, reached=0; const construct=Reflect.construct, apply=Reflect.apply;
let seed=(SEED*2654435769)|1; function rnd(n){ seed^=seed<<13; seed^=seed>>>17; seed^=seed<<5; return (seed>>>0)%n }
let fns=[], ok=[];
// By name: goja forgets its own globals here once the script has declared one.
"Object Function Array String Number BigInt RegExp Date Boolean Proxy Reflect Error AggregateError TypeError Math JSON ArrayBuffer DataView Uint8Array Uint8ClampedArray Int16Array Float16Array Float64Array BigInt64Array Symbol WeakSet WeakMap Map Set Promise Iterator parseInt parseFloat isNaN isFinite decodeURI decodeURIComponent encodeURI encodeURIComponent escape unescape".split(" ").forEach(function(n){
	var c=globalThis[n]; if(c==null || typeof c!=="function" && typeof c!=="object" || c===globalThis) return;
	if(typeof c==="function") fns.push(c);
	[c, c.prototype, Object.getPrototypeOf(c)].forEach(function(o){ if(o==null || o===Function.prototype && n!=="Array" || o===Object.prototype && n!=="Object") return;
		Object.getOwnPropertyNames(o).concat(Object.getOwnPropertySymbols(o)).forEach(function(k){ var d=Object.getOwnPropertyDescriptor(o,k); if(d && typeof d.value==="function") fns.push(d.value) }) })
});
[[].values(), new Map().entries(), new Set().values(), "".matchAll(/a/g), ""[Symbol.iterator](), [].values().map(function(x){return x})].forEach(function(it){
	var p=Object.getPrototypeOf(it); Object.getOwnPropertyNames(p).forEach(function(k){ if(typeof p[k]==="function") fns.push(p[k]) }) });
function fresh(){ switch(rnd(26)){
	case 0: return "abc".repeat(rnd(100000)); case 1: return "äö€".repeat(rnd(50000)); case 2: return rnd(1000);
	case 3: return rnd(9)?7:4294967295; case 4: return rnd(9)?1e5:1e9; case 5: return rnd(9)?0:9007199254740991; case 6: return -1; case 7: return {length:rnd(9)?50:4294967295};
	case 8: return {length:rnd(100000)}; case 9: return Array(rnd(100000)); case 10: return Array(rnd(9)?9:4294967295); case 11: return [1,2,3];
	case 12: return Array(rnd(2000)).fill("xy".repeat(rnd(5000))); case 13: return /a|b/g; case 14: return /(?:)/g; case 15: return new Uint8Array(rnd(100000));
	case 16: return function(x){return x}; case 17: return function(){return "z".repeat(1000)}; case 18: return new Map([[1,2]]); case 19: return new Set([1,2,3]);
	case 20: return 12345678901234567890n; case 21: return Symbol.iterator; case 22: return undefined; case 23: return new Date(0); case 24: return ""; default: return "$&$&" } }
let pool=[]; for(var i=0;i<12;i++) pool.push(fresh());
function some(){ return rnd(3)===0 ? fresh() : pool[rnd(pool.length)] }
for(;;){ let n=rnd(fns.length), f=fns[n], a=[]; for(var i=rnd(4);i>0;i--) a.push(some());
	calls++; try { var v=rnd(8)===0 ? construct(f,a) : apply(f, some(), a); worked++; if(!ok[n]){ok[n]=1; reached++} if(v!==undefined && v!==null) pool[rnd(pool.length)]=v } catch(e) {} }`

func TestRandomCallsProcess(t *testing.T) {
	arg, ok := os.LookupEnv("GOJA_RANDOM")
	if !ok {
		t.Skip("run by TestRandomCallsStayWithinTheLimits")
	}
	seed, _ := strconv.Atoi(arg)
	const limit, each = 32 << 20, 250 * time.Millisecond
	kinds := map[string]int{}
	var calls, worked, reached, all int64
	var worst uint64
	var longest time.Duration
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); seed += 1000 {
		fmt.Printf("SEED %d\n", seed)
		var peak atomic.Uint64
		stop, done := make(chan struct{}), make(chan struct{})
		runtime.GC()
		go func() {
			defer close(done)
			for {
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				peak.Store(max(peak.Load(), m.HeapInuse+m.StackInuse))
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}()
		r := New()
		r.SetMemoryLimit(limit)
		r.SetRegexpMatchTimeout(300 * time.Millisecond)
		timer := time.AfterFunc(each, func() { r.Interrupt("time") })
		start := time.Now()
		_, err := r.RunString(strings.Replace(randomCalls, "SEED", strconv.Itoa(seed), 1))
		took := time.Since(start)
		timer.Stop()
		close(stop)
		<-done
		kinds[attackKind(err)]++
		if v := r.Get("calls"); v != nil {
			calls += v.ToInteger()
			worked += r.Get("worked").ToInteger()
			reached = max(reached, r.Get("reached").ToInteger())
			if v, err := r.RunString("fns.length"); err == nil {
				all = max(all, v.ToInteger())
			}
		}
		if attackKind(err) == "error" {
			fmt.Printf("NOTE seed %d: %.200v\n", seed, err)
		}
		if peak.Load() > 12*limit || took > each+2*time.Second {
			fmt.Printf("BAD seed %d: %d MB in %s, ended with %.200v\n", seed, peak.Load()>>20, took, err)
		}
		worst, longest = max(worst, peak.Load()), max(longest, took)
	}
	fmt.Printf("RANDOM %d calls, %d without an exception, at most %d of %d functions in one program, %v, highest peak %d MB, longest %s\n", calls, worked, reached, all, kinds, worst>>20, longest)
}

func TestRandomCallsStayWithinTheLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a while")
	}
	first, _ := strconv.Atoi(os.Getenv("GOJA_RANDOM_FIRST"))
	for i := 1; i <= 3; i++ {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run=^TestRandomCallsProcess$", "-test.timeout=40s")
			cmd.Env = append(os.Environ(), "GOJA_RANDOM="+strconv.Itoa(first+i), "GOMAXPROCS=3")
			out, err := cmd.CombinedOutput()
			s := string(out)
			_, sum, ok := strings.Cut(s, "RANDOM ")
			if err != nil || !ok {
				at := max(strings.LastIndex(s, "SEED "), 0)
				t.Fatalf("the process died: %v\n%.900s", err, s[at:])
			}
			sum, _, _ = strings.Cut(sum, "\n")
			t.Log(strings.Count(s, "SEED "), "programs:", sum)
			for _, l := range strings.Split(s, "\n") {
				if strings.HasPrefix(l, "BAD ") {
					t.Error(l)
				}
			}
		})
	}
}

func BenchmarkLimits(b *testing.B) {
	for name, js := range map[string]string{
		"objects": `var a=[]; for(var i=0;i<20000;i++){a.push({id:i,name:"n"+i})} a.filter(x=>x.id%2).map(x=>x.name+"!").join(",").length`,
		"loop":    `var s=0; for(var i=0;i<300000;i++) s=(s+i*3)%1000; s`,
		"calls":   `function f(a,b){return a+b} var s=0; for(var i=0;i<100000;i++) s=f(s,i); s`,
		"natives": `var s=0; for(var i=0;i<100000;i++) s+=Math.abs(-i)+"abc".charCodeAt(1); s`,
	} {
		p := MustCompile("", js, false)
		for _, limit := range []int64{0, 64 << 20} {
			b.Run(fmt.Sprintf("%s/limit=%dMB", name, limit>>20), func(b *testing.B) {
				for b.Loop() {
					r := New()
					r.SetMemoryLimit(limit)
					if _, err := r.RunProgram(p); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// Growing the stack must not copy it so often that the limit is only reached
// long after anybody stopped waiting. Counted in bytes, since time varies.
func TestDeepRecursionReachesTheLimitSoon(t *testing.T) {
	const limit = 16 << 20
	r := New()
	r.SetMemoryLimit(limit)
	before := r.processAllocs()
	_, err := r.RunString(`(function f() { return f() + 1; })()`)
	var m *MemoryLimitError
	if !errors.As(err, &m) {
		t.Fatalf("got %v, want a MemoryLimitError", err)
	}
	if n := r.processAllocs() - before; n > 20*limit {
		t.Fatalf("allocated %d MB to fill %d MB", n>>20, limit>>20)
	}
}
