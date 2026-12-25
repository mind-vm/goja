package goja

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// The scripts here try to take more memory, stack or time than they are given.
// Each runs in a process of its own, because what they aim at ends the process.
const (
	attackMemory = 64 << 20
	attackTime   = 3 * time.Second

	// What the process may take at its peak, heap and stacks together. The
	// limit is on what a script holds; garbage and the collector come on top.
	// An array that grows is there twice while it is copied, with its numbers
	// beside it, about three times the limit; and Go's collector lets the heap
	// double from there. When it runs is chance, so most runs stay well below.
	attackPeak = 7 * attackMemory
	// How late a script may end after its time is up.
	attackGrace = 4 * time.Second
)

var attacks = map[string]string{
	// Growing step by step, in the script's own loop.
	"push":            `var a=[]; for(;;) a.push({x:a.length})`,
	"push numbers":    `var a=[]; for(;;) a.push(1.5)`,
	"linked list":     `var l=null; for(;;) l={next:l}`,
	"properties":      `var o={}; for(var i=0;;i++) o["k"+i]=i`,
	"index props":     `var o={}; for(var i=0;;i++) o[i]=i`,
	"Map":             `var m=new Map(); for(var i=0;;i++) m.set(i,i)`,
	"Set of objects":  `var m=new Set(); for(;;) m.add({})`,
	"WeakMap":         `var m=new WeakMap(), k=[]; for(;;){var o={}; k.push(o); m.set(o,{})}`,
	"symbols":         `var o={}; for(;;) o[Symbol("x")]=1`,
	"closures":        `var a=[]; for(;;) (function(){var big=[1,2,3,4,5,6,7,8]; a.push(function(){return big})})()`,
	"private fields":  `class A{#x=[1,2,3]}; var a=[]; for(;;) a.push(new A())`,
	"generators":      `function* g(){var x=[1,2,3]; yield x}; var a=[]; for(;;){var i=g(); i.next(); a.push(i)}`,
	"typed arrays":    `var a=[]; for(;;) a.push(new Uint8Array(1e6))`,
	"many strings":    `var a=[]; for(var i=0;;i++) a.push("some text that is long enough to matter "+i)`,
	"symbol registry": `for(var i=0;;i++) Symbol.for("k"+i)`,
	"globals":         `for(var i=0;;i++) globalThis["g"+i]=[i]`,
	"dates":           `var a=[]; for(;;) a.push(new Date())`,
	"regexps":         `var a=[]; for(var i=0;;i++) a.push(new RegExp("a"+i))`,
	"errors":          `var a=[]; for(;;) a.push(new Error("x"))`,
	"arguments":       `var a=[]; function f(){a.push(arguments)}; for(;;) f(1,2,3,4)`,
	"BigInts":         `var a=[], b=1n<<100000n; for(;;) a.push(b+1n)`,
	"catching it":     `var a=[]; for(;;){ try { for(;;) a.push("x".repeat(1000)+a.length) } catch(e) {} finally { a.push(1) } }`,

	// Hidden where a measurement could miss it.
	"in bind":            `var f=function(){}; for(var i=0;;i++) f=f.bind(null, "x".repeat(100000)+i)`,
	"in bound list":      `var a=[]; for(var i=0;;i++) a.push((function(){}).bind(null, ("x".repeat(100000)+i).split("").length, "y".repeat(100000)+i))`,
	"in a resolver":      `var a=[]; for(var i=0;;i++) new Promise(r=>{ r(["x".repeat(100000)+i]); a.push(r) })`,
	"in pending jobs":    `for(var i=0;;i++) Promise.resolve("x".repeat(100000)+i).then(()=>0)`,
	"in then":            `var a=[], p=new Promise(()=>0); for(let i=0;;i++){ let s=("x".repeat(100000)+i).toUpperCase(); p.then(()=>s) }`,
	"in Iterator.map":    `var a=[]; for(let i=0;;i++){ let s=("x".repeat(100000)+i).toUpperCase(); a.push([1].values().map(()=>s)) }`,
	"in next":            `var a=[]; for(let i=0;;i++){ let s=("x".repeat(100000)+i).toUpperCase(); a.push(Iterator.prototype.take.call({get next(){return ()=>s}},1)) }`,
	"in Promise.all":     `var a=[]; for(var i=0;;i++) a.push(Promise.all(["x".repeat(100000)+i, new Promise(()=>0)]))`,
	"in finally":         `var a=[], p=new Promise(()=>0); for(let i=0;;i++){ let s=("x".repeat(100000)+i).toUpperCase(); a.push(p.finally(()=>s)) }`,
	"in flatMap":         `var a=[]; for(let i=0;;i++){ var h=[0].values().flatMap(()=>[("x".repeat(100000)+i).toUpperCase(),1]); h.next(); a.push(h) }`,
	"in Iterator.concat": `var a=[]; for(let i=0;;i++) a.push(Iterator.concat([("x".repeat(100000)+i).toUpperCase()]))`,
	"in a proxy":         `var a=[]; for(let i=0;;i++) a.push(Proxy.revocable({s:("x".repeat(100000)+i).toUpperCase()},{}).revoke)`,
	"in an async fn":     `var a=[]; for(let i=0;;i++) (async function(){ var s=("x".repeat(100000)+i).toUpperCase(); await new Promise(r=>a.push(r)); return s })()`,
	"in a getter":        `var a=[]; for(let i=0;;i++){ let s=("x".repeat(100000)+i).toUpperCase(); a.push({get x(){return s}}) }`,

	// One call that asks for too much.
	"repeat":              `"abcdefgh".repeat(1<<28)`,
	"repeat unicode":      `"äöü€".repeat(1<<27)`,
	"padStart":            `"x".padStart(2e9)`,
	"padEnd":              `"ä".padEnd(2e9, "ö")`,
	"doubling":            `var s="ab"; for(;;) s+=s`,
	"doubling, used":      `var s="ab"; for(var i=0;i<40;i++) s+=s; s.indexOf("c")`,
	"template":            "var s='ab'; for(;;) s=`${s}${s}`",
	"concat":              `var s="x".repeat(1e6), a=[]; a.length=5000; a.fill(s); s.concat.apply(s,a)`,
	"join":                `var a=[]; a.length=2000; a.fill("x".repeat(1e6)); a.join("")`,
	"join a separator":    `Array(1e5).join("x".repeat(1e5))`,
	"join holes":          `Array(4294967295).join("ab")`,
	"toString":            `var a=[]; a.length=2000; a.fill("x".repeat(1e6)); ""+a`,
	"toString tree":       `var a=["x".repeat(100)]; for(var i=0;i<40;i++) a=[a,a]; ""+a`,
	"replace":             `"a".repeat(1e5).replace(/a/g, "x".repeat(1e5))`,
	"replace itself":      `"a".repeat(1e5).replace(/a/g, "$&$'$` + "`" + `")`,
	"replaceAll":          `"a".repeat(1e5).replaceAll("a", "x".repeat(1e5))`,
	"replace with fn":     `var s="x".repeat(1e5); "a".repeat(1e5).replace(/a/g, ()=>s)`,
	"split":               `var b=[], s="a,".repeat(2e6); for(;;) b.push(s.split(","))`,
	"split chars":         `"ab".repeat(1e7).split("")`,
	"spread string":       `[..."ab".repeat(1e7)]`,
	"match":               `"ab".repeat(1e7).match(/a/g)`,
	"matchAll":            `[..."ab".repeat(1e7).matchAll(/a/g)]`,
	"JSON tree":           `var a=["x".repeat(100)]; for(var i=0;i<40;i++) a=[a,a]; JSON.stringify(a)`,
	"JSON long":           `var a=[]; a.length=2000; a.fill("x".repeat(1e6)); JSON.stringify(a)`,
	"JSON indent":         `var a=[1]; for(var i=0;i<20;i++) a=[a,a]; JSON.stringify(a,null,10)`,
	"JSON.parse":          `var s="["+"{},".repeat(5e6)+"1]"; JSON.parse(s)`,
	"JSON.parse object":   `var s="{"; for(var i=0;i<4e5;i++) s+='"k'+i+'":['+i+'],'; JSON.parse(s+'"z":1}')`,
	"flat tree":           `var a=[1]; for(var i=0;i<40;i++) a=[a,a]; a.flat(Infinity)`,
	"concat arrays":       `var a=Array(1e6).fill(0); a.concat.apply(a, Array(200).fill(a))`,
	"fill":                `Array(4294967295).fill(0)`,
	"length":              `var a=[]; a.length=4294967295; a.fill(1)`,
	"Array.from":          `Array.from({length:4294967295})`,
	"Array.from fn":       `Array.from({length:4294967295}, (x,i)=>({i}))`,
	"apply":               `Math.max.apply(null, {length:4e9})`,
	"slice holes":         `Array.prototype.slice.call({length:4294967295})`,
	"toSorted holes":      `Array.prototype.toSorted.call({length:4294967295})`,
	"with holes":          `Array.prototype.with.call({length:4294967295},0,0)`,
	"map holes":           `Array(4294967295).map(x=>x)`,
	"keys":                `[...Array(4294967295).keys()]`,
	"entries":             `var o={}; for(var i=0;i<1e5;i++)o["k"+i]=1; var a=[]; for(;;) a.push(Object.entries(o))`,
	"keys of a string":    `var s="ab".repeat(1e7), a=[]; for(;;) a.push(Object.getOwnPropertyNames(s))`,
	"entries of a string": `Object.entries("ab".repeat(1e7))`,
	"groupBy":             `Object.groupBy({length:1e9,[Symbol.iterator]:function*(){for(var i=0;;i++) yield i}}, i=>i)`,
	"new Set":             `new Set({[Symbol.iterator]:function*(){for(var i=0;;i++) yield i}})`,
	"new Map native":      `new Map(Array(4294967295).entries())`,
	"iterator toArray":    `Array(4294967295).keys().toArray()`,
	"ArrayBuffer":         `new ArrayBuffer(8e9)`,
	"Float64Array":        `new Float64Array(1e9)`,
	"Float64Array.from":   `Float64Array.from({length:1e9})`,
	"toHex":               `var a=new Uint8Array(3e7), b=[]; for(;;) b.push(a.toHex())`,
	"typed join":          `new Uint8Array(3e7).join("abcdefghij")`,
	"encodeURI":           `encodeURIComponent("€".repeat(1e7))`,
	"normalize":           `"\uFDFA".repeat(1e7).normalize("NFKD")`,
	"BigInt shift":        `1n << 1000000000n`,
	"BigInt power":        `3n ** 100000000n`,
	"BigInt square":       `var b=3n; for(;;) b*=b`,
	"BigInt text":         `var b=(1n<<8000000n)-1n; for(;;) b.toString()`,
	"BigInt parse":        `for(;;) BigInt("9".repeat(5e6))`,

	// Deep enough to overflow the stack of the goroutine, or slow in its square.
	"recursion":             `(function f(){f()})()`,
	"recursion, caught":     `function f(){ try { f() } finally { f() } } f()`,
	"toString recursion":    `var a={toString(){return ""+a}}; ""+a`,
	"getter recursion":      `var o={get x(){return o.x}}; o.x`,
	"callback recursion":    `function f(){[1].map(f)} f()`,
	"sort recursion":        `function f(){[2,1].sort(f)} f()`,
	"replace recursion":     `function f(){"a".replace(/a/,f)} f()`,
	"toJSON recursion":      `var o={toJSON(){return JSON.stringify(o)}}; JSON.stringify(o)`,
	"reviver recursion":     `function f(){return JSON.parse("1",f)} f()`,
	"construct recursion":   `class A{constructor(){new A()}} new A()`,
	"proxy recursion":       `var p=new Proxy({}, {get(t,k,r){return r[k]}}); p.x`,
	"proxy of proxies":      `var p={}; for(var i=0;i<3e5;i++) p=new Proxy(p,{}); p.x; p.x=1; Object.keys(p); "x" in p`,
	"proxy handlers":        `var h={}; for(var i=0;i<3e5;i++) h=new Proxy({},h); h.x`,
	"callable proxies":      `var p=function(){}; for(var i=0;i<3e5;i++) p=new Proxy(p,{}); p()`,
	"bind chain":            `var f=function(){}; for(var i=0;i<2e5;i++) f=f.bind(); f(); new f(); ({}) instanceof f`,
	"nested stringify":      `var a=[]; for(var i=0;i<3e5;i++)a=[a]; JSON.stringify(a)`,
	"nested join":           `var a=[]; for(var i=0;i<3e5;i++)a=[a]; a.join()`,
	"nested flat":           `var a=[]; for(var i=0;i<3e5;i++)a=[a]; a.flat(Infinity)`,
	"nested parse":          `JSON.parse("[".repeat(5e6))`,
	"nested parse object":   `JSON.parse('{"a":'.repeat(3e6))`,
	"nested parse mixed":    `JSON.parse('[{"a":'.repeat(2e6))`,
	"nested revive":         `var a="1"; for(var i=0;i<9000;i++) a="["+a+"]"; JSON.parse(a,(k,v)=>v)`,
	"prototype chain":       `var o={}; for(var i=0;i<1e6;i++) o=Object.create(o); o.x`,
	"prototypes by new":     `var o={}; for(var i=0;i<1e6;i++){ var F=function(){}; F.prototype=o; o=new F() } o.x`,
	"prototypes by class":   `var C=class{}; for(var i=0;i<1e6;i++) C=class extends C{}; C.x; new C()`,
	"prototypes top down":   `var a=[]; for(var i=0;i<4e5;i++)a.push({}); for(var i=0;i<4e5-1;i++) Object.setPrototypeOf(a[i],a[i+1]); a[0].x`,
	"prototypes literal":    `var o={}; for(var i=0;i<1e6;i++) o={__proto__:o}; o.x`,
	"iterator chain":        `var it=[1].values(); for(var i=0;i<3e5;i++) it=it.map(x=>x); it.next()`,
	"nested regexp":         `new RegExp("(".repeat(1e6)+")".repeat(1e6))`,
	"nested regexp unicode": `new RegExp("(?=".repeat(3e5)+")".repeat(3e5),"u")`,
	"long rope":             `var s="x"; for(var i=0;i<2e6;i++) s="abcdefghijklmnopqrstuvwxyzabcdefghijk"+s; s.indexOf("y")`,
	"instanceof chain":      `var f=function(){}; for(var i=0;i<2e5;i++) f=f.bind(); ({}) instanceof f`,

	// Long without a single instruction of the script.
	"native loop":        `for(;;) Array(4294967295).indexOf(1)`,
	"native loop object": `Array.prototype.indexOf.call({length:9007199254740991},1)`,
	"includes":           `Array.prototype.includes.call({length:9007199254740991},1)`,
	"reverse":            `Array.prototype.reverse.call({length:9007199254740991})`,
	"lastIndexOf":        `Array.prototype.lastIndexOf.call({length:9007199254740991},1)`,
	"copyWithin":         `Array.prototype.copyWithin.call({length:9007199254740991},0,1)`,
	"shift":              `Array.prototype.shift.call({length:9007199254740991})`,
	"unshift":            `Array.prototype.unshift.call({length:9007199254740990},1)`,
	"splice":             `Array.prototype.splice.call({length:9007199254740990},0,1)`,
	"every native":       `Array.prototype.every.call({length:9007199254740991},Boolean)`,
	"sort native":        `var a=[]; for(var i=0;i<3e5;i++)a.push((i*7919)%300007); for(;;) a.toSorted()`,
	"indexOf square":     `("a".repeat(2e6)+"b").indexOf("a".repeat(1e6)+"c")`,
	"indexOf square ü":   `("ü".repeat(2e6)+"b").indexOf("ü".repeat(1e6)+"c")`,
	"lastIndexOf ü":      `("ü".repeat(2e6)+"b").lastIndexOf("c"+"ü".repeat(1e6))`,
	"replaceAll square":  `("ü".repeat(2e6)+"b").replaceAll("ü".repeat(1e6)+"c","")`,
	"split square":       `("ü".repeat(2e6)+"b").split("ü".repeat(1e6)+"c")`,
	"set operations":     `var s=new Set([1]); s.union({size:1,has(){},keys(){return {next(){return {value:1}}}}})`,
	"backtracking":       `/^(a+)+$/.test("a".repeat(50)+"b")`,
	"async loop":         `async function f(){ for(;;) await 0 } f()`,
	"promise loop":       `(function f(){ Promise.resolve().then(f) })()`,
	"thenable loop":      `var t={then(r){r(t)}}; Promise.resolve(t)`,
}

type attackResult struct {
	Err     string
	Kind    string // memory, time, stack, error, "" for a script that ended
	Peak    uint64
	Took    time.Duration
	Fatal   string `json:",omitempty"`
	Measure int
}

func attackKind(err error) string {
	var mem *MemoryLimitError
	var stack *StackOverflowError
	var intr *InterruptedError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &mem):
		return "memory"
	case errors.As(err, &stack):
		return "stack"
	case errors.As(err, &intr):
		return "time"
	}
	return "error"
}

// TestAttackProcess is the process of one attack.
func TestAttackProcess(t *testing.T) {
	name, ok := os.LookupEnv("GOJA_ATTACK")
	if !ok {
		t.Skip("run by TestAttacks")
	}
	runtime.GC()
	var peak uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapInuse+m.StackInuse)
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	r := New()
	r.SetMemoryLimit(attackMemory)
	r.SetRegexpMatchTimeout(time.Second)
	timer := time.AfterFunc(attackTime, func() { r.Interrupt("time") })
	start := time.Now()
	_, err := r.RunString(attacks[name])
	took := time.Since(start)
	timer.Stop()
	close(stop)
	<-done
	res := attackResult{Kind: attackKind(err), Peak: peak, Took: took, Measure: r.lim.measures}
	if err != nil {
		res.Err, _, _ = strings.Cut(err.Error(), "\n")
		res.Err = res.Err[:min(len(res.Err), 100)]
	}
	// The Runtime has to be usable afterwards, for the next script.
	r.ClearInterrupt()
	r.globalObject.self.setOwnStr("a", _undefined, false)
	if v, err := r.RunString(`[1,2,3].map(x=>x*2).join()`); err != nil || v.String() != "2,4,6" {
		if attackKind(err) != "memory" { // the script may have left its values in globals
			res.Fatal = fmt.Sprintf("the Runtime is broken afterwards: %v, %v", v, err)
		}
	}
	b, _ := json.Marshal(res)
	fmt.Printf("ATTACK %s\n", b)
}

func TestAttacks(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a process for each script")
	}
	only := os.Getenv("GOJA_ATTACK_ONLY")
	var mu sync.Mutex
	var worst attackResult
	t.Cleanup(func() { t.Logf("highest peak: %d MB, longest: %s", worst.Peak>>20, worst.Took) })
	t.Run("all", func(t *testing.T) {
		gate := make(chan struct{}, max(runtime.NumCPU()/3, 1))
		for name := range attacks {
			if only != "" && !strings.Contains(name, only) {
				continue
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				gate <- struct{}{}
				defer func() { <-gate }()
				cmd := exec.Command(os.Args[0], "-test.run=^TestAttackProcess$", "-test.timeout=30s")
				cmd.Env = append(os.Environ(), "GOJA_ATTACK="+name, "GOMEMLIMIT=off", "GOGC=100", "GOMAXPROCS=3")
				out, _ := cmd.CombinedOutput()
				_, line, ok := strings.Cut(string(out), "ATTACK ")
				if !ok {
					t.Fatalf("the process died: %.300s", out)
				}
				line, _, _ = strings.Cut(line, "\n")
				var res attackResult
				if err := json.Unmarshal([]byte(line), &res); err != nil {
					t.Fatal(err, line)
				}
				mu.Lock()
				worst.Peak, worst.Took = max(worst.Peak, res.Peak), max(worst.Took, res.Took)
				mu.Unlock()
				t.Logf("%-7s peak %4d MB in %5.2fs, %d measurements  %s", res.Kind, res.Peak>>20, res.Took.Seconds(), res.Measure, res.Err)
				if res.Fatal != "" {
					t.Error(res.Fatal)
				}
				if res.Peak > attackPeak {
					t.Errorf("the process took %d MB, at most %d are fine", res.Peak>>20, attackPeak>>20)
				}
				if res.Took > attackTime+attackGrace {
					t.Errorf("it ended after %s, its time was %s", res.Took, attackTime)
				}
			})
		}
	})
}
