package promlinter

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil/promlint"
	dto "github.com/prometheus/client_model/go"
	"golang.org/x/tools/go/packages"
)

var (
	metricsType       map[string]dto.MetricType
	constMetricArgNum map[string]int
	validOptsFields   map[string]bool
	lintFuncText      map[string][]string
	LintFuncNames     []string
)

func init() {
	metricsType = map[string]dto.MetricType{
		"Counter":         dto.MetricType_COUNTER,
		"NewCounter":      dto.MetricType_COUNTER,
		"NewCounterVec":   dto.MetricType_COUNTER,
		"Gauge":           dto.MetricType_GAUGE,
		"NewGauge":        dto.MetricType_GAUGE,
		"NewGaugeVec":     dto.MetricType_GAUGE,
		"NewHistogram":    dto.MetricType_HISTOGRAM,
		"NewHistogramVec": dto.MetricType_HISTOGRAM,
		"NewSummary":      dto.MetricType_SUMMARY,
		"NewSummaryVec":   dto.MetricType_SUMMARY,
	}

	constMetricArgNum = map[string]int{
		"MustNewConstMetric": 3,
		"MustNewHistogram":   4,
		"MustNewSummary":     4,
		"NewLazyConstMetric": 3,
	}

	// Doesn't contain ConstLabels since we don't need this field here.
	validOptsFields = map[string]bool{
		"Name":      true,
		"Namespace": true,
		"Subsystem": true,
		"Help":      true,
	}

	lintFuncText = map[string][]string{
		"Help":                     {"no help text"},
		"MetricUnits":              {"use base unit"},
		"Counter":                  {"counter metrics should"},
		"HistogramSummaryReserved": {"non-histogram", "non-summary"},
		"MetricTypeInName":         {"metric name should not include type"},
		"ReservedChars":            {"metric names should not contain ':'"},
		"CamelCase":                {"'snake_case' not 'camelCase'"},
		"lintUnitAbbreviations":    {"metric names should not contain abbreviated units"},
	}

	LintFuncNames = []string{"Help", "MetricUnits", "Counter", "HistogramSummaryReserved",
		"MetricTypeInName", "ReservedChars", "CamelCase", "lintUnitAbbreviations"}
}

type Setting struct {
	Strict            bool
	DisabledLintFuncs []string
}

// Issue contains metric name, error text and metric position.
type Issue struct {
	Text   string
	Metric string
	Pos    token.Position
}

type MetricFamilyWithPos struct {
	MetricFamily *dto.MetricFamily
	Pos          token.Position
}

func (m *MetricFamilyWithPos) Labels() []string {
	var arr []string
	if len(m.MetricFamily.Metric) > 0 {
		for _, label := range m.MetricFamily.Metric[0].Label {
			// Always print just the label name, regardless of whether it has a value (const label) or not (variable label)
			arr = append(arr, strings.Trim(*label.Name, `"`))
		}
	}
	return arr
}

type visitor struct {
	fs             *token.FileSet
	metrics        []MetricFamilyWithPos
	issues         []Issue
	strict         bool
	file           *ast.File
	imports        map[string]string          // Import alias -> package path
	packageInfo    map[string]*packages.Package // Package path -> package info
	currentPackage string
	moduleRoot     string
}

type opt struct {
	namespace string
	subsystem string
	name      string

	help    string
	helpSet bool

	labels      []string
	constLabels map[string]string
}

// findModuleRootFromFiles detects the Go module root from file paths
func findModuleRootFromFiles(filePaths []string) string {
	for _, path := range filePaths {
		if path != "" && path != "<unknown>" {
			return findModuleRoot(path)
		}
	}
	return ""
}

// findModuleRoot walks up the directory tree to find go.mod
func findModuleRoot(startPath string) string {
	path := filepath.Dir(startPath)
	for {
		if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			// Reached filesystem root
			return ""
		}
		path = parent
	}
}

// buildImportsMap extracts import paths and their aliases from a file
func (v *visitor) buildImportsMap(file *ast.File) {
	for _, imp := range file.Imports {
		pkgPath := strings.Trim(imp.Path.Value, `"`)
		alias := ""

		if imp.Name != nil {
			alias = imp.Name.Name
		} else {
			// If no alias, use the last component of the package path
			parts := strings.Split(pkgPath, "/")
			alias = parts[len(parts)-1]
		}

		v.imports[alias] = pkgPath
	}
}

// preloadPackages loads type information for all imported packages
func (v *visitor) preloadPackages(filePaths []string) {
	if v.moduleRoot == "" {
		return
	}

	cfg := &packages.Config{
		Mode: packages.NeedTypes | packages.NeedTypesInfo,
		Dir:  v.moduleRoot,
	}

	// Load all imported packages
	pkgPaths := make([]string, 0, len(v.imports))
	for _, path := range v.imports {
		pkgPaths = append(pkgPaths, path)
	}

	if len(pkgPaths) == 0 {
		return
	}

	pkgs, err := packages.Load(cfg, pkgPaths...)
	if err != nil {
		return
	}

	for _, pkg := range pkgs {
		if pkg.Types != nil {
			v.packageInfo[pkg.ID] = pkg
			if pkg.PkgPath != "" {
				v.packageInfo[pkg.PkgPath] = pkg
			}
		}
	}
}

// resolveConstantValue looks up a constant in loaded packages
func (v *visitor) resolveConstantValue(pkgAlias, constName string) (string, bool) {
	pkgPath, ok := v.imports[pkgAlias]
	if !ok {
		return "", false
	}

	pkg, ok := v.packageInfo[pkgPath]
	if !ok {
		pkg, ok = v.packageInfo[strings.TrimPrefix(pkgPath, "github.com/")]
		if !ok {
			return "", false
		}
	}

	if pkg == nil {
		return "", false
	}

	// Look up the constant in the package's type info
	if pkg.Types == nil {
		return "", false
	}

	obj := pkg.Types.Scope().Lookup(constName)
	if obj == nil {
		return "", false
	}

	// Ensure it's a constant
	c, ok := obj.(*types.Const)
	if !ok {
		return "", false
	}

	// Get the constant value
	val := c.Val()
	if val.Kind() != constant.String {
		return "", false
	}

	// Extract the string value (removing quotes)
	return constant.StringVal(val), true
}

func RunList(fs *token.FileSet, files []*ast.File, strict bool) []MetricFamilyWithPos {
	v := &visitor{
		fs:           fs,
		metrics:      make([]MetricFamilyWithPos, 0),
		issues:       make([]Issue, 0),
		strict:       strict,
		packageInfo:  make(map[string]*packages.Package),
		imports:      make(map[string]string),
		currentPackage: "",
	}

	// Extract file paths and detect module root for package loading
	var filePaths []string
	fs.Iterate(func(f *token.File) bool {
		filePaths = append(filePaths, f.Name())
		return true
	})
	v.moduleRoot = findModuleRootFromFiles(filePaths)

	for _, file := range files {
		v.file = file
		v.imports = make(map[string]string)
		v.buildImportsMap(file)
		v.preloadPackages(filePaths)
		ast.Walk(v, file)
	}

	sort.Slice(v.metrics, func(i, j int) bool {
		return v.metrics[i].Pos.String() < v.metrics[j].Pos.String()
	})
	return v.metrics
}

func RunLint(fs *token.FileSet, files []*ast.File, s Setting) []Issue {
	v := &visitor{
		fs:           fs,
		metrics:      make([]MetricFamilyWithPos, 0),
		issues:       make([]Issue, 0),
		strict:       s.Strict,
		packageInfo:  make(map[string]*packages.Package),
		imports:      make(map[string]string),
		currentPackage: "",
	}

	// Extract file paths and detect module root for package loading
	var filePaths []string
	fs.Iterate(func(f *token.File) bool {
		filePaths = append(filePaths, f.Name())
		return true
	})
	v.moduleRoot = findModuleRootFromFiles(filePaths)

	for _, file := range files {
		v.file = file
		v.imports = make(map[string]string)
		v.buildImportsMap(file)
		v.preloadPackages(filePaths)
		ast.Walk(v, file)
	}

	// lint metrics
	for _, mfp := range v.metrics {
		problems, err := promlint.NewWithMetricFamilies([]*dto.MetricFamily{mfp.MetricFamily}).Lint()
		if err != nil {
			panic(err)
		}

		for _, p := range problems {
			for _, disabledFunc := range s.DisabledLintFuncs {
				for _, pattern := range lintFuncText[disabledFunc] {
					if strings.Contains(p.Text, pattern) {
						goto END
					}
				}
			}

			v.issues = append(v.issues, Issue{
				Pos:    mfp.Pos,
				Metric: p.Metric,
				Text:   p.Text,
			})

		END:
		}
	}

	return v.issues
}

func (v *visitor) Visit(n ast.Node) ast.Visitor {
	if n == nil {
		return v
	}

	switch t := n.(type) {
	case *ast.CallExpr:
		return v.parseCallerExpr(t)

	case *ast.SendStmt:
		return v.parseSendMetricChanExpr(t)

	default:
	}

	return v
}

func (v *visitor) addMetric(mfp *MetricFamilyWithPos) {
	for _, m := range v.metrics {
		if mfp.MetricFamily.String() == m.MetricFamily.String() {
			return
		}
	}

	v.metrics = append(v.metrics, *mfp)
}

func (v *visitor) parseCallerExpr(call *ast.CallExpr) ast.Visitor {
	var (
		metricType dto.MetricType
		methodName string
		ok         bool
	)

	switch stmt := call.Fun.(type) {

	/*
		That's the case of setting alias . to client_golang/prometheus or promauto package.

			import . "github.com/prometheus/client_golang/prometheus"
			metric := NewCounter(CounterOpts{})
	*/
	case *ast.Ident:
		if stmt.Name == "NewCounterFunc" {
			return v.parseOpts(call.Args, dto.MetricType_COUNTER)
		}

		if stmt.Name == "NewGaugeFunc" {
			return v.parseOpts(call.Args, dto.MetricType_GAUGE)
		}

		if metricType, ok = metricsType[stmt.Name]; !ok {
			return v
		}

		methodName = stmt.Name

	/*
		This case covers the most of cases to initialize metrics.

			prometheus.NewCounter(CounterOpts{})

			promauto.With(nil).NewCounter(CounterOpts{})

			factory := promauto.With(nil)
			factory.NewCounter(CounterOpts{})

			prometheus.NewCounterFunc()
	*/
	case *ast.SelectorExpr:
		if stmt.Sel.Name == "NewCounterFunc" {
			return v.parseOpts(call.Args, dto.MetricType_COUNTER)
		}

		if stmt.Sel.Name == "NewGaugeFunc" {
			return v.parseOpts(call.Args, dto.MetricType_GAUGE)
		}

		if stmt.Sel.Name == "NewFamilyGenerator" && len(call.Args) == 5 {
			return v.parseKSMMetrics(call.Args[0], call.Args[1], call.Args[2])
		}

		if metricType, ok = metricsType[stmt.Sel.Name]; !ok {
			return v
		}

		methodName = stmt.Sel.Name

	default:
		return v
	}

	argNum := 1
	if strings.HasSuffix(methodName, "Vec") {
		argNum = 2
	}
	// The methods used to initialize metrics should have at least one arg.
	if len(call.Args) < argNum && v.strict {
		v.issues = append(v.issues, Issue{
			Pos:    v.fs.Position(call.Pos()),
			Metric: "",
			Text:   fmt.Sprintf("%s should have at least %d arguments", methodName, argNum),
		})
		return v
	}

	if len(call.Args) == 0 {
		return v
	}

	return v.parseOpts(call.Args, metricType)
}

func (v *visitor) parseOpts(optArgs []ast.Expr, metricType dto.MetricType) ast.Visitor {
	// position for the first arg of the CallExpr
	optsPosition := v.fs.Position(optArgs[0].Pos())
	opts := v.parseOptsExpr(optArgs[0])

	var metric *dto.Metric
	if len(optArgs) > 1 {
		// parse labels
		if labelOpts := v.parseOptsExpr(optArgs[1]); labelOpts != nil && len(labelOpts.labels) > 0 {
			metric = &dto.Metric{}
			for idx, _ := range labelOpts.labels {
				metric.Label = append(metric.Label,
					&dto.LabelPair{
						Name: &labelOpts.labels[idx],
					})
			}
		}
	}

	if opts == nil {
		return v
	}

	// Add const labels from opts to the metric
	if opts != nil && len(opts.constLabels) > 0 {
		if metric == nil {
			metric = &dto.Metric{}
		}
		for k, v := range opts.constLabels {
			metric.Label = append(metric.Label,
				&dto.LabelPair{
					Name:  &k,
					Value: &v,
				})
		}
	}

	currentMetric := dto.MetricFamily{
		Type: &metricType,
	}

	if !opts.helpSet {
		currentMetric.Help = nil
	} else {
		currentMetric.Help = &opts.help
	}

	if metric != nil {
		currentMetric.Metric = append(currentMetric.Metric, metric)
	}

	metricName := prometheus.BuildFQName(opts.namespace, opts.subsystem, opts.name)
	// We skip the invalid metric if the name is an empty string.
	// This kind of metric declaration might be used as a stud metric
	// https://github.com/thanos-io/thanos/blob/main/cmd/thanos/tools_bucket.go#L538.
	if metricName == "" {
		return v
	}
	currentMetric.Name = &metricName

	v.addMetric(&MetricFamilyWithPos{MetricFamily: &currentMetric, Pos: optsPosition})
	return v
}

// Parser for kube-state-metrics generators.
func (v *visitor) parseKSMMetrics(nameArg ast.Node, helpArg ast.Node, metricTypeArg ast.Node) ast.Visitor {
	optsPosition := v.fs.Position(nameArg.Pos())
	currentMetric := dto.MetricFamily{}
	name, ok := v.parseValue("name", nameArg)
	if !ok {
		return v
	}
	currentMetric.Name = &name

	help, ok := v.parseValue("help", helpArg)
	if !ok {
		return v
	}
	currentMetric.Help = &help

	switch stmt := metricTypeArg.(type) {
	case *ast.SelectorExpr:
		if metricType, ok := metricsType[stmt.Sel.Name]; !ok {
			return v
		} else {
			currentMetric.Type = &metricType
		}
	}

	v.addMetric(&MetricFamilyWithPos{MetricFamily: &currentMetric, Pos: optsPosition})

	return v
}

func (v *visitor) parseSendMetricChanExpr(chExpr *ast.SendStmt) ast.Visitor {
	var (
		ok             bool
		requiredArgNum int
		methodName     string
		metricType     dto.MetricType
	)

	call, ok := chExpr.Value.(*ast.CallExpr)
	if !ok {
		return v
	}

	switch stmt := call.Fun.(type) {
	case *ast.Ident:
		if requiredArgNum, ok = constMetricArgNum[stmt.Name]; !ok {
			return v
		}
		methodName = stmt.Name

	case *ast.SelectorExpr:
		if requiredArgNum, ok = constMetricArgNum[stmt.Sel.Name]; !ok {
			return v
		}
		methodName = stmt.Sel.Name
	}

	if len(call.Args) < requiredArgNum && v.strict {
		v.issues = append(v.issues, Issue{
			Metric: "",
			Pos:    v.fs.Position(call.Pos()),
			Text:   fmt.Sprintf("%s should have at least %d arguments", methodName, requiredArgNum),
		})
		return v
	}

	if len(call.Args) == 0 {
		return v
	}

	descCall := v.parseConstMetricOptsExpr(call.Args[0])
	if descCall == nil {
		return v
	}

	metric := &dto.MetricFamily{
		Name: descCall.name,
		Help: descCall.help,
	}

	if len(descCall.labels) > 0 {
		m := &dto.Metric{}
		for idx, _ := range descCall.labels {
			m.Label = append(m.Label,
				&dto.LabelPair{
					Name: &descCall.labels[idx],
				})
		}

		for idx, _ := range descCall.constLabels {
			m.Label = append(m.Label,
				&dto.LabelPair{
					Name:  &descCall.constLabels[idx][0],
					Value: &descCall.constLabels[idx][1],
				})
		}

		metric.Metric = append(metric.Metric, m)
	}

	switch methodName {
	case "MustNewConstMetric", "NewLazyConstMetric":
		switch t := call.Args[1].(type) {
		case *ast.Ident:
			metric.Type = getConstMetricType(t.Name)
		case *ast.SelectorExpr:
			metric.Type = getConstMetricType(t.Sel.Name)
		}

	case "MustNewHistogram":
		metricType = dto.MetricType_HISTOGRAM
		metric.Type = &metricType
	case "MustNewSummary":
		metricType = dto.MetricType_SUMMARY
		metric.Type = &metricType
	}

	v.addMetric(&MetricFamilyWithPos{MetricFamily: metric, Pos: v.fs.Position(call.Pos())})
	return v
}

func (v *visitor) parseOptsExpr(n ast.Node) *opt {
	switch stmt := n.(type) {
	case *ast.CompositeLit:
		return v.parseCompositeOpts(stmt)

	case *ast.Ident:
		if stmt.Obj != nil {
			if decl, ok := stmt.Obj.Decl.(*ast.AssignStmt); ok && len(decl.Rhs) > 0 {
				if t, ok := decl.Rhs[0].(*ast.CompositeLit); ok {
					return v.parseCompositeOpts(t)
				}
			}
		}

	case *ast.UnaryExpr:
		return v.parseOptsExpr(stmt.X)
	}

	return nil
}

func (v *visitor) parseCompositeOpts(stmt *ast.CompositeLit) *opt {
	metricOption := &opt{}

	for _, elt := range stmt.Elts {

		// labels - handle string literals
		label, ok := elt.(*ast.BasicLit)
		if ok {
			metricOption.labels = append(metricOption.labels, strings.Trim(label.Value, `"`))
			continue
		}

		// labels - handle identifier references (e.g., verbLabel, hostLabel) or imported constants
		ident, ok := elt.(*ast.Ident)
		if ok {
			// For identifiers, try to resolve their value
			if ident.Obj != nil && ident.Obj.Decl != nil {
				if valSpec, ok := ident.Obj.Decl.(*ast.ValueSpec); ok && len(valSpec.Values) > 0 {
					if strVal, ok := valSpec.Values[0].(*ast.BasicLit); ok {
						metricOption.labels = append(metricOption.labels, strings.Trim(strVal.Value, `"`))
						continue
					}
				}
			}
			// If we can't resolve it, use the identifier name as a placeholder
			metricOption.labels = append(metricOption.labels, ident.Name)
			continue
		}

		// labels - handle selector expressions (e.g., testpkg.EnvironmentLabel)
		sel, ok := elt.(*ast.SelectorExpr)
		if ok {
			// Try to resolve the selector using parseValue
			if resolved, ok := v.parseValue("label", sel); ok {
				metricOption.labels = append(metricOption.labels, resolved)
			} else {
				// Fallback: use the selector name
				metricOption.labels = append(metricOption.labels, sel.Sel.Name)
			}
			continue
		}

		kvExpr, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}

		// const labels
		if key, ok := kvExpr.Key.(*ast.BasicLit); ok {

			if metricOption.constLabels == nil {
				metricOption.constLabels = map[string]string{}
			}

			// only accept literal string value
			//
			//  {
			//  	"key": "some-string-literal",
			//  }
			switch val := kvExpr.Value.(type) {
			case *ast.BasicLit:
				metricOption.constLabels[key.Value] = val.Value

			default:
				metricOption.constLabels[key.Value] = "?" // use a placeholder for the const label
			}

			continue
		}

		object, ok := kvExpr.Key.(*ast.Ident)
		if !ok {
			continue
		}

		// Handle ConstLabels field - it contains a map of label key-value pairs
		if object.Name == "ConstLabels" {
			if metricOption.constLabels == nil {
				metricOption.constLabels = map[string]string{}
			}

			// ConstLabels is expected to be a composite literal (map)
			if lit, ok := kvExpr.Value.(*ast.CompositeLit); ok {
				for _, elt := range lit.Elts {
					// Each element should be a KeyValueExpr
					if kvp, ok := elt.(*ast.KeyValueExpr); ok {
						var keyStr string
						
					// Extract the key - can be BasicLit (string literal), Ident (constant reference), or SelectorExpr (imported constant)
					if keyLit, ok := kvp.Key.(*ast.BasicLit); ok {
						keyStr = strings.Trim(keyLit.Value, `"`)
					} else if keyIdent, ok := kvp.Key.(*ast.Ident); ok {
						// Key is an identifier - try to resolve it
						if resolvedKey, ok := v.parseValue("ConstLabelKey", keyIdent); ok {
							keyStr = resolvedKey
						} else {
							keyStr = keyIdent.Name // Use identifier name as fallback
						}
					} else if keySel, ok := kvp.Key.(*ast.SelectorExpr); ok {
						// Key is a selector expression (e.g., package.Constant) - try to resolve it
						if resolvedKey, ok := v.parseValue("ConstLabelKey", keySel); ok {
							keyStr = resolvedKey
						} else {
							// Fallback: use the last part of selector
							keyStr = keySel.Sel.Name
						}
					} else {
						continue // Skip if we can't determine the key
					}
						
						// Parse the value using parseValue to handle imported constants
						valStr, ok := v.parseValue("ConstLabels["+keyStr+"]", kvp.Value)
						if ok {
							metricOption.constLabels[keyStr] = valStr
						} else {
							metricOption.constLabels[keyStr] = "?"
						}
					}
				}
			}
			continue
		}

		if _, ok := validOptsFields[object.Name]; !ok {
			continue
		}

		// If failed to parse field value, stop parsing.
		stringLiteral, ok := v.parseValue(object.Name, kvExpr.Value)
		if !ok {
			return nil
		}

		switch object.Name {
		case "Namespace":
			metricOption.namespace = stringLiteral
		case "Subsystem":
			metricOption.subsystem = stringLiteral
		case "Name":
			metricOption.name = stringLiteral
		case "Help":
			metricOption.help = stringLiteral
			metricOption.helpSet = true
		}
	}

	return metricOption
}

func (v *visitor) parseValue(object string, n ast.Node) (string, bool) {

	switch t := n.(type) {

	// make sure it is string literal value
	case *ast.BasicLit:
		if t.Kind == token.STRING {
			return mustUnquote(t.Value), true
		}

		return "", false

	case *ast.Ident:
		if t.Obj == nil {
			return "", false
		}

		switch vs := t.Obj.Decl.(type) {

		case *ast.ValueSpec:
			// var some string = "some string"
			return v.parseValue(object, vs)

		case *ast.AssignStmt:
			// TODO:
			// some := "some string"
			return "", false

		default:
			return "", false
		}

	case *ast.ValueSpec:
		if len(t.Values) == 0 {
			return "", false
		}

		return v.parseValue(object, t.Values[0])

	// For binary expr, we only support adding two strings like `foo` + `bar`.
	case *ast.BinaryExpr:
		if t.Op == token.ADD {
			x, ok := v.parseValue(object, t.X)
			if !ok {
				return "", false
			}

			y, ok := v.parseValue(object, t.Y)
			if !ok {
				return "", false
			}

			return x + y, true
		}

	// Handle package.Constant selector expressions
	case *ast.SelectorExpr:
		if ident, ok := t.X.(*ast.Ident); ok {
			// Try to resolve imported constant
			if val, ok := v.resolveConstantValue(ident.Name, t.Sel.Name); ok {
				return val, true
			}
			// Fall back to placeholder
			return ident.Name + "." + t.Sel.Name, true
		}

	// We can only cover some basic cases here
	case *ast.CallExpr:
		return v.parseValueCallExpr(object, t)

	default:
		if v.strict {
			v.issues = append(v.issues, Issue{
				Pos:    v.fs.Position(n.Pos()),
				Metric: "",
				Text:   fmt.Sprintf("parsing %s with type %T is not supported", object, t),
			})
		}
	}

	return "", false
}

func (v *visitor) parseValueCallExpr(object string, call *ast.CallExpr) (string, bool) {
	var (
		methodName string
		namespace  string
		subsystem  string
		name       string
		ok         bool
	)
	switch expr := call.Fun.(type) {
	case *ast.SelectorExpr:
		methodName = expr.Sel.Name
	case *ast.Ident:
		methodName = expr.Name
	default:
		return "", false
	}

	if methodName == "BuildFQName" && len(call.Args) == 3 {
		namespace, ok = v.parseValue("namespace", call.Args[0])
		if !ok {
			return "", false
		}
		subsystem, ok = v.parseValue("subsystem", call.Args[1])
		if !ok {
			return "", false
		}
		name, ok = v.parseValue("name", call.Args[2])
		if !ok {
			return "", false
		}
		return prometheus.BuildFQName(namespace, subsystem, name), true
	}

	if v.strict {
		v.issues = append(v.issues, Issue{
			Metric: "",
			Pos:    v.fs.Position(call.Pos()),
			Text:   fmt.Sprintf("parsing %s with function %s is not supported", object, methodName),
		})
	}

	return "", false
}

func (v *visitor) parseConstMetricOptsExpr(n ast.Node) *descCallExpr {
	switch stmt := n.(type) {
	case *ast.CallExpr:
		return v.parseNewDescCallExpr(stmt)

	case *ast.Ident:
		if stmt.Obj != nil {
			switch t := stmt.Obj.Decl.(type) {
			case *ast.AssignStmt:
				if len(t.Rhs) > 0 {
					if call, ok := t.Rhs[0].(*ast.CallExpr); ok {
						return v.parseNewDescCallExpr(call)
					}
				}
			case *ast.ValueSpec:
				if len(t.Values) > 0 {
					if call, ok := t.Values[0].(*ast.CallExpr); ok {
						return v.parseNewDescCallExpr(call)
					}
				}
			}

			if v.strict {
				v.issues = append(v.issues, Issue{
					Pos:    v.fs.Position(stmt.Pos()),
					Metric: "",
					Text:   fmt.Sprintf("parsing desc of type %T is not supported", stmt.Obj.Decl),
				})
			}
		}

	default:
		if v.strict {
			v.issues = append(v.issues, Issue{
				Pos:    v.fs.Position(stmt.Pos()),
				Metric: "",
				Text:   fmt.Sprintf("parsing desc of type %T is not supported", stmt),
			})
		}
	}

	return nil
}

type descCallExpr struct {
	name, help  *string
	labels      []string
	constLabels [][2]string
}

func (v *visitor) parseNewDescCallExpr(call *ast.CallExpr) *descCallExpr {
	var (
		help string
		name string
		ok   bool
	)

	switch expr := call.Fun.(type) {
	case *ast.Ident:
		if expr.Name != "NewDesc" {
			if v.strict {
				v.issues = append(v.issues, Issue{
					Pos:    v.fs.Position(expr.Pos()),
					Metric: "",
					Text:   fmt.Sprintf("parsing desc with function %s is not supported", expr.Name),
				})
			}
			return nil
		}
	case *ast.SelectorExpr:
		if expr.Sel.Name != "NewDesc" {
			if v.strict {
				v.issues = append(v.issues, Issue{
					Pos:    v.fs.Position(expr.Sel.Pos()),
					Metric: "",
					Text:   fmt.Sprintf("parsing desc with function %s is not supported", expr.Sel.Name),
				})
			}
			return nil
		}
	default:
		if v.strict {
			v.issues = append(v.issues, Issue{
				Pos:    v.fs.Position(expr.Pos()),
				Metric: "",
				Text:   fmt.Sprintf("parsing desc of %T is not supported", expr),
			})
		}
		return nil
	}

	// k8s.io/component-base/metrics.NewDesc has 6 args
	// while prometheus.NewDesc has 4 args
	if len(call.Args) < 4 && v.strict {
		v.issues = append(v.issues, Issue{
			Metric: "",
			Pos:    v.fs.Position(call.Pos()),
			Text:   "NewDesc should have at least 4 args",
		})
		return nil
	}

	name, ok = v.parseValue("fqName", call.Args[0])
	if !ok {
		return nil
	}

	help, ok = v.parseValue("help", call.Args[1])
	if !ok {
		return nil
	}

	res := &descCallExpr{
		name: &name,
		help: &help,
	}

	if x, ok := call.Args[2].(*ast.CompositeLit); ok {
		opt := v.parseCompositeOpts(x)
		if opt == nil {
			return nil
		}

		res.labels = opt.labels
	}

	if x, ok := call.Args[3].(*ast.CompositeLit); ok {
		opt := v.parseCompositeOpts(x)
		if opt == nil {
			return nil
		}

		for k, v := range opt.constLabels {
			res.constLabels = append(res.constLabels, [2]string{k, v})
		}
	}

	return res
}

func mustUnquote(str string) string {
	stringLiteral, err := strconv.Unquote(str)
	if err != nil {
		panic(err)
	}

	return stringLiteral
}

func getConstMetricType(name string) *dto.MetricType {
	metricType := dto.MetricType_UNTYPED
	if name == "CounterValue" {
		metricType = dto.MetricType_COUNTER
	} else if name == "GaugeValue" {
		metricType = dto.MetricType_GAUGE
	}

	return &metricType
}
