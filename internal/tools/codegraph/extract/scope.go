package extract

import (
	"go/ast"
	"go/token"
)

// binding is one declared name; a hidden binding shadows outer names but never resolves (go.dev/issue/50956).
type binding struct {
	pos    token.Pos
	hidden bool
}

type scope struct {
	outer *scope
	names map[string]*binding
}

func newScope(outer *scope) *scope { return &scope{outer: outer, names: make(map[string]*binding)} }

// insert keeps the first binding of a name, as go/parser did, so a redeclaration is never the scope's binding.
func (s *scope) insert(name string, b *binding) *binding {
	if alt := s.names[name]; alt != nil {
		return alt
	}
	s.names[name] = b
	return nil
}

// fileNames answers the three questions go/parser's deprecated object resolution answered for one file.
type fileNames struct {
	uses map[*ast.Ident]*binding
	top  *scope
}

// unresolved reports an identifier that binds to no declaration in this file.
func (n fileNames) unresolved(id *ast.Ident) bool { return n.uses[id] == nil }

// topLevel reports an identifier bound to this file's top-level declaration of its name.
func (n fileNames) topLevel(id *ast.Ident) bool {
	b := n.uses[id]
	return b != nil && n.top.names[id.Name] == b
}

// declaring reports an identifier that is the declaring occurrence of its binding.
func (n fileNames) declaring(id *ast.Ident) bool {
	b := n.uses[id]
	return b != nil && b.pos == id.Pos()
}

// labels is one function body's label scope; jumps resolve when the body closes.
type labels struct {
	outer   *labels
	names   map[string]*binding
	targets []*ast.Ident
}

// resolver mirrors the walk order of go/parser/resolver.go so shadowing and declaration order bind the same way.
type resolver struct {
	names   fileNames
	cur     *scope
	pending []*ast.Ident
	labels  *labels
}

func resolveNames(f *ast.File) fileNames {
	top := newScope(nil)
	r := &resolver{names: fileNames{uses: make(map[*ast.Ident]*binding), top: top}, cur: top}
	for _, decl := range f.Decls {
		ast.Walk(r, decl)
	}
	for _, id := range r.pending {
		if b := top.names[id.Name]; b != nil {
			r.names.uses[id] = b
		}
	}
	return r.names
}

func (r *resolver) open()  { r.cur = newScope(r.cur) }
func (r *resolver) close() { r.cur = r.cur.outer }

// declare binds idents in s; the binding sits at the first ident of the same name, as go/parser placed it.
func (r *resolver) declare(s *scope, hidden bool, idents ...*ast.Ident) {
	for _, id := range idents {
		b := &binding{pos: firstNamed(idents, id.Name), hidden: hidden}
		if !hidden {
			r.names.uses[id] = b
		}
		if id.Name != "_" {
			s.insert(id.Name, b)
		}
	}
}

func firstNamed(idents []*ast.Ident, name string) token.Pos {
	for _, id := range idents {
		if id.Name == name {
			return id.Pos()
		}
	}
	return token.NoPos
}

// shortVar binds the identifiers of a := left side; a name already in the current block rebinds to it.
func (r *resolver) shortVar(lhs []ast.Expr) {
	var idents []*ast.Ident
	for _, x := range lhs {
		if id, ok := x.(*ast.Ident); ok {
			idents = append(idents, id)
		}
	}
	for _, id := range idents {
		b := &binding{pos: firstNamed(idents, id.Name)}
		r.names.uses[id] = b
		if id.Name == "_" {
			continue
		}
		if alt := r.cur.insert(id.Name, b); alt != nil {
			r.names.uses[id] = alt
		}
	}
}

// resolve binds id to the innermost visible declaration; collected misses retry against the top scope at the end.
func (r *resolver) resolve(id *ast.Ident, collect bool) {
	if id.Name == "_" {
		return
	}
	for s := r.cur; s != nil; s = s.outer {
		if b := s.names[id.Name]; b != nil {
			if !b.hidden {
				r.names.uses[id] = b
			}
			return
		}
	}
	if collect {
		r.pending = append(r.pending, id)
	}
}

func (r *resolver) Visit(node ast.Node) ast.Visitor {
	if r.expr(node) || r.stmt(node) || r.control(node) || r.decl(node) {
		return nil
	}
	return r
}

// expr resolves names in an expression; a selector resolves only its operand, as .Sel has no qualified resolution.
func (r *resolver) expr(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.Ident:
		r.resolve(n, true)
	case *ast.FuncLit:
		r.open()
		defer r.close()
		r.funcType(n.Type)
		r.body(n.Body)
	case *ast.SelectorExpr:
		ast.Walk(r, n.X)
	case *ast.StructType:
		r.open()
		defer r.close()
		r.fieldList(n.Fields)
	case *ast.FuncType:
		r.open()
		defer r.close()
		r.funcType(n)
	case *ast.CompositeLit:
		r.compositeLit(n)
	case *ast.InterfaceType:
		r.open()
		defer r.close()
		r.fieldList(n.Methods)
	default:
		return false
	}
	return true
}

// compositeLit resolves an identifier key only when it binds; a miss is not collected (go.dev/issue/45160).
func (r *resolver) compositeLit(n *ast.CompositeLit) {
	if n.Type != nil {
		ast.Walk(r, n.Type)
	}
	for _, e := range n.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			ast.Walk(r, e)
			continue
		}
		if id, ok := kv.Key.(*ast.Ident); ok {
			r.resolve(id, false)
		} else {
			ast.Walk(r, kv.Key)
		}
		ast.Walk(r, kv.Value)
	}
}

func (r *resolver) stmt(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.LabeledStmt:
		if r.labels != nil {
			b := &binding{pos: n.Label.Pos()}
			r.names.uses[n.Label] = b
			if n.Label.Name != "_" && r.labels.names[n.Label.Name] == nil {
				r.labels.names[n.Label.Name] = b
			}
		}
		ast.Walk(r, n.Stmt)
	case *ast.AssignStmt:
		r.walkExprs(n.Rhs)
		if n.Tok == token.DEFINE {
			r.shortVar(n.Lhs)
		} else {
			r.walkExprs(n.Lhs)
		}
	case *ast.BranchStmt:
		if n.Tok != token.FALLTHROUGH && n.Label != nil && r.labels != nil {
			r.labels.targets = append(r.labels.targets, n.Label)
		}
	case *ast.BlockStmt:
		r.open()
		defer r.close()
		r.walkStmts(n.List)
	case *ast.CaseClause:
		r.walkExprs(n.List)
		r.open()
		defer r.close()
		r.walkStmts(n.Body)
	case *ast.CommClause:
		r.open()
		defer r.close()
		if n.Comm != nil {
			ast.Walk(r, n.Comm)
		}
		r.walkStmts(n.Body)
	case *ast.SelectStmt:
		if n.Body != nil {
			r.walkStmts(n.Body.List)
		}
	default:
		return false
	}
	return true
}

func (r *resolver) control(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.IfStmt:
		r.open()
		defer r.close()
		r.walkOptional(n.Init, n.Cond, n.Body, n.Else)
	case *ast.SwitchStmt:
		r.switchStmt(n)
	case *ast.TypeSwitchStmt:
		r.typeSwitch(n)
	case *ast.ForStmt:
		r.open()
		defer r.close()
		r.walkOptional(n.Init, n.Cond, n.Post, n.Body)
	case *ast.RangeStmt:
		r.rangeStmt(n)
	default:
		return false
	}
	return true
}

// switchStmt opens the extra tag scope go/parser opened when an init statement is present.
func (r *resolver) switchStmt(n *ast.SwitchStmt) {
	r.open()
	defer r.close()
	if n.Init != nil {
		ast.Walk(r, n.Init)
	}
	if n.Tag != nil {
		if n.Init != nil {
			r.open()
			defer r.close()
		}
		ast.Walk(r, n.Tag)
	}
	if n.Body != nil {
		r.walkStmts(n.Body.List)
	}
}

func (r *resolver) typeSwitch(n *ast.TypeSwitchStmt) {
	if n.Init != nil {
		r.open()
		defer r.close()
		ast.Walk(r, n.Init)
	}
	r.open()
	defer r.close()
	ast.Walk(r, n.Assign)
	if n.Body != nil {
		r.walkStmts(n.Body.List)
	}
}

// rangeStmt walks non-identifier keys before binding a := key and value, as go/parser did.
func (r *resolver) rangeStmt(n *ast.RangeStmt) {
	r.open()
	defer r.close()
	ast.Walk(r, n.X)
	var lhs []ast.Expr
	for _, x := range []ast.Expr{n.Key, n.Value} {
		if x != nil {
			lhs = append(lhs, x)
		}
	}
	if n.Tok == token.DEFINE {
		for _, x := range lhs {
			if _, ok := ast.Unparen(x).(*ast.Ident); !ok && x != nil {
				ast.Walk(r, x)
			}
		}
		r.shortVar(lhs)
	} else {
		r.walkExprs(lhs)
	}
	ast.Walk(r, n.Body)
}

func (r *resolver) decl(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.GenDecl:
		r.genDecl(n)
	case *ast.FuncDecl:
		r.funcDecl(n)
	default:
		return false
	}
	return true
}

// genDecl keeps type-parameter scopes open to the end of the group, as go/parser's deferred closes did.
func (r *resolver) genDecl(n *ast.GenDecl) {
	opened := 0
	for _, spec := range n.Specs {
		switch s := spec.(type) {
		case *ast.ValueSpec:
			r.walkExprs(s.Values)
			if s.Type != nil {
				ast.Walk(r, s.Type)
			}
			r.declare(r.cur, false, s.Names...)
		case *ast.TypeSpec:
			r.declare(r.cur, false, s.Name)
			if s.TypeParams != nil {
				r.open()
				opened++
				r.typeParams(s.TypeParams)
			}
			ast.Walk(r, s.Type)
		}
	}
	for range opened {
		r.close()
	}
}

func (r *resolver) funcDecl(n *ast.FuncDecl) {
	r.open()
	defer r.close()
	r.receiver(n.Recv)
	if n.Type.TypeParams != nil {
		r.typeParams(n.Type.TypeParams)
	}
	r.resolveList(n.Type.Params)
	r.resolveList(n.Type.Results)
	r.declareList(n.Recv)
	r.declareList(n.Type.Params)
	r.declareList(n.Type.Results)
	r.body(n.Body)
	if n.Recv == nil && n.Name.Name != "init" {
		r.declare(r.names.top, false, n.Name)
	}
}

// receiver declares receiver type parameters hidden, then resolves the receiver type itself.
func (r *resolver) receiver(recv *ast.FieldList) {
	if recv == nil || len(recv.List) == 0 {
		return
	}
	typ := recv.List[0].Type
	if ptr, ok := typ.(*ast.StarExpr); ok {
		typ = ptr.X
	}
	var params []ast.Expr
	switch t := typ.(type) {
	case *ast.IndexExpr:
		params, typ = []ast.Expr{t.Index}, t.X
	case *ast.IndexListExpr:
		params, typ = t.Indices, t.X
	}
	resolve := []ast.Expr{typ}
	for _, x := range params {
		if id, ok := x.(*ast.Ident); ok {
			r.declare(r.cur, true, id)
		} else {
			resolve = append(resolve, x)
		}
	}
	for _, x := range resolve {
		if x != nil {
			ast.Walk(r, x)
		}
	}
	for _, f := range recv.List[1:] {
		if f.Type != nil {
			ast.Walk(r, f.Type)
		}
	}
}

func (r *resolver) funcType(t *ast.FuncType) {
	r.resolveList(t.Params)
	r.resolveList(t.Results)
	r.declareList(t.Params)
	r.declareList(t.Results)
}

func (r *resolver) fieldList(list *ast.FieldList) {
	r.resolveList(list)
	r.declareList(list)
}

// typeParams declares before resolving so constraints may name sibling parameters.
func (r *resolver) typeParams(list *ast.FieldList) {
	r.declareList(list)
	r.resolveList(list)
}

func (r *resolver) resolveList(list *ast.FieldList) {
	if list == nil {
		return
	}
	for _, f := range list.List {
		if f.Type != nil {
			ast.Walk(r, f.Type)
		}
	}
}

func (r *resolver) declareList(list *ast.FieldList) {
	if list == nil {
		return
	}
	for _, f := range list.List {
		r.declare(r.cur, false, f.Names...)
	}
}

// body runs a function body under its own label scope; labels bind only within that one scope.
func (r *resolver) body(b *ast.BlockStmt) {
	if b == nil {
		return
	}
	r.labels = &labels{outer: r.labels, names: make(map[string]*binding)}
	r.walkStmts(b.List)
	for _, id := range r.labels.targets {
		if lb := r.labels.names[id.Name]; lb != nil {
			r.names.uses[id] = lb
		}
	}
	r.labels = r.labels.outer
}

func (r *resolver) walkExprs(list []ast.Expr) {
	for _, x := range list {
		ast.Walk(r, x)
	}
}

func (r *resolver) walkStmts(list []ast.Stmt) {
	for _, s := range list {
		ast.Walk(r, s)
	}
}

// walkOptional walks the nodes in order, skipping absent optional parts (nil Init, Post, Else, Cond).
func (r *resolver) walkOptional(nodes ...ast.Node) {
	for _, n := range nodes {
		if n != nil {
			ast.Walk(r, n)
		}
	}
}
