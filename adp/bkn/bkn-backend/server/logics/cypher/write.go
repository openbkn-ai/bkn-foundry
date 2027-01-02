// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"

	"github.com/antlr4-go/antlr/v4"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher/parsing"
)

// WriteStatement is a statement that writes objects, as an action runs it. It is never run as it
// is: Read is an ordinary query that finds the objects and computes the values, subject to every
// permission a query is, and Changes say what each of its rows writes. The query interface stays
// read-only.
type WriteStatement struct {
	// Parameters are the $parameters the statement uses, by name.
	Parameters []WriteParameter
	// Changes are the objects one row of the read creates, changes or deletes, each variable
	// once, in the order the statement first names them.
	Changes []WriteChange

	reading string // the MATCH clauses as written; empty when the statement only creates
}

// WriteParameter is a $parameter of a statement that writes. One that is Optional is only ever
// assigned to a property as it is, so leaving it out leaves the property as it is.
type WriteParameter struct {
	Name     string
	Optional bool
}

// WriteChange is what the statement does to one of its variables.
type WriteChange struct {
	Operation    string // interfaces.ACTION_TYPE_ADD, ACTION_TYPE_MODIFY or ACTION_TYPE_DELETE
	ObjectTypeID string
	Values       []WriteValue // empty for a delete

	variable string
	index    int
}

// WriteValue is the value one property gets.
type WriteValue struct {
	Property string

	column    string // the column of the read that holds the value, when it takes one
	text      string // the value as written
	value     Expression
	parameter string // the parameter, when the value is one
}

// writeNumberPlaces is how many decimal places a computed value keeps, so that adding 0.1 and 0.2
// does not write 0.30000000000000004.
const writeNumberPlaces = 6

// matchesColumn counts the matches of a read that nothing written takes a value from.
const matchesColumn = "matches"

// ParseWrite reads a statement that writes objects. It needs no network: whether the object types
// and the properties exist is checked against them, and the read is checked as a query is.
func ParseWrite(statement string) (*WriteStatement, error) {
	tree, err := Parse(statement)
	if err != nil {
		return nil, err
	}
	part, err := writingPart(tree)
	if err != nil {
		return nil, err
	}
	w := &writeReader{matched: map[string]NodeRef{}, relationships: map[string]bool{}, changeOf: map[string]int{},
		computed: map[string]bool{}, statement: &WriteStatement{}}
	if err := w.read(part.AllOC_ReadingClause(), part); err != nil {
		return nil, err
	}
	for _, clause := range part.AllOC_UpdatingClause() {
		if err := w.update(clause); err != nil {
			return nil, err
		}
	}
	names := map[string]bool{}
	if err := collectParameterNames(tree, names); err != nil {
		return nil, err
	}
	for name := range names {
		w.statement.Parameters = append(w.statement.Parameters, WriteParameter{Name: name, Optional: !w.computed[name]})
	}
	sort.Slice(w.statement.Parameters, func(i, j int) bool {
		return w.statement.Parameters[i].Name < w.statement.Parameters[j].Name
	})
	return w.statement, nil
}

// writingPart is the only part of a statement that reads first and then writes once.
func writingPart(tree parsing.IOC_CypherContext) (parsing.IOC_SinglePartQueryContext, error) {
	statement := tree.OC_Statement()
	if statement == nil {
		return nil, &Unsupported{Feature: "empty statement"}
	}
	regular := statement.OC_Query().OC_RegularQuery()
	if regular == nil {
		return nil, unsupported(statement.OC_Query(), "procedure calls")
	}
	if unions := regular.AllOC_Union(); len(unions) > 0 {
		return nil, unsupportedf(unions[0], "UNION in a statement that writes", "write one MATCH and what it changes")
	}
	if multi := regular.OC_SingleQuery().OC_MultiPartQuery(); multi != nil {
		return nil, unsupportedf(multi.OC_With(0), "WITH in a statement that writes",
			"MATCH the objects and write them once; a value that needs an aggregate takes a function that returns the changes")
	}
	part := regular.OC_SingleQuery().OC_SinglePartQuery()
	if len(part.AllOC_UpdatingClause()) == 0 {
		return nil, unsupportedf(part, "a statement that writes nothing", "add SET, CREATE or DELETE")
	}
	if returning := part.OC_Return(); returning != nil {
		return nil, unsupportedf(returning, "RETURN after writing", "the execution records what was written")
	}
	return part, nil
}

type writeReader struct {
	statement     *WriteStatement
	matched       map[string]NodeRef
	relationships map[string]bool
	changeOf      map[string]int  // by variable
	computed      map[string]bool // parameters a condition or a calculation needs
}

func (w *writeReader) read(reading []parsing.IOC_ReadingClauseContext, part antlr.ParserRuleContext) error {
	if len(reading) == 0 {
		return nil
	}
	query, err := analyzeReading(reading, part, nameScope{})
	if err != nil {
		return err
	}
	for _, node := range query.Pattern.Nodes {
		if node.Variable != "" && !node.Anonymous {
			w.matched[node.Variable] = node
		}
	}
	for _, edge := range query.Pattern.Edges {
		if edge.Variable != "" {
			w.relationships[edge.Variable] = true
		}
	}
	clauses := make([]string, 0, len(reading))
	for _, clause := range reading {
		clauses = append(clauses, sourceText(clause))
		if err := collectParameterNames(clause, w.computed); err != nil {
			return err
		}
	}
	w.statement.reading = strings.Join(clauses, "\n")
	return nil
}

func (w *writeReader) update(clause parsing.IOC_UpdatingClauseContext) error {
	switch {
	case clause.OC_Create() != nil:
		for _, part := range clause.OC_Create().OC_Pattern().AllOC_PatternPart() {
			if err := w.create(part); err != nil {
				return err
			}
		}
	case clause.OC_Set() != nil:
		for _, item := range clause.OC_Set().AllOC_SetItem() {
			if err := w.set(item); err != nil {
				return err
			}
		}
	case clause.OC_Delete() != nil:
		if clause.OC_Delete().DETACH() != nil {
			return unsupportedf(clause, "DETACH DELETE",
				"relationships follow from the properties of the objects; MATCH what belongs to the object and DELETE it too")
		}
		for _, expression := range clause.OC_Delete().AllOC_Expression() {
			if err := w.delete(expression); err != nil {
				return err
			}
		}
	case clause.OC_Remove() != nil:
		return unsupportedf(clause, "REMOVE", "clear a property with SET p.property = null")
	default:
		return unsupportedf(clause, "MERGE", "CREATE a new object, or MATCH an existing one and SET its properties")
	}
	return nil
}

func (w *writeReader) create(part parsing.IOC_PatternPartContext) error {
	if part.OC_Variable() != nil {
		return unsupported(part, "path variables")
	}
	element := part.OC_AnonymousPatternPart().OC_PatternElement()
	for element.OC_NodePattern() == nil {
		element = element.OC_PatternElement()
	}
	if len(element.AllOC_PatternElementChain()) > 0 {
		return unsupportedf(part, "creating a relationship",
			"objects are related by their properties: set those the relation type maps")
	}
	node := element.OC_NodePattern()
	variable := ""
	if named := node.OC_Variable(); named != nil {
		var err error
		if variable, err = namedIdentifier(named, "variable name"); err != nil {
			return err
		}
		if _, created := w.changeOf[variable]; created || w.bound(variable) {
			return unsupportedf(node, "creating an object under a name in use", "%q is already another object here", variable)
		}
	}
	labels := node.OC_NodeLabels()
	if labels == nil {
		return unsupportedf(node, "creating an object of no object type", "name its object type, as in CREATE (n:object_type {...})")
	}
	if len(labels.AllOC_NodeLabel()) != 1 {
		return unsupportedf(node, "multiple labels on one node", "an object has exactly one object type")
	}
	label, err := namedIdentifier(labels.OC_NodeLabel(0).OC_LabelName(), "label")
	if err != nil {
		return err
	}
	if node.OC_Properties() == nil {
		return unsupportedf(node, "creating an object without properties", "give at least its primary key")
	}
	properties := node.OC_Properties().OC_MapLiteral()
	if properties == nil {
		return unsupportedf(node, "creating an object from a map parameter", "write the properties out, as in {name: $name}")
	}
	change := w.change(variable, interfaces.ACTION_TYPE_ADD, label)
	for i, key := range properties.AllOC_PropertyKeyName() {
		property, err := namedIdentifier(key, "property name")
		if err != nil {
			return err
		}
		if err := w.assign(change, key, property, properties.OC_Expression(i)); err != nil {
			return err
		}
	}
	return nil
}

func (w *writeReader) set(item parsing.IOC_SetItemContext) error {
	target := item.OC_PropertyExpression()
	if target == nil {
		if item.OC_NodeLabels() != nil {
			return unsupportedf(item, "changing the object type of an object", "CREATE a new object instead")
		}
		return unsupportedf(item, "SET of a whole object", "set each property, as in SET p.property = value")
	}
	if len(target.AllOC_PropertyLookup()) != 1 {
		return unsupportedf(target, "SET of a nested property", "set a whole property, as in SET p.property = value")
	}
	if target.OC_Atom().OC_Variable() == nil {
		return unsupportedf(target, "SET of this expression", "set a property of a matched object, as in SET p.property = value")
	}
	variable, err := namedIdentifier(target.OC_Atom().OC_Variable(), "variable name")
	if err != nil {
		return err
	}
	property, err := namedIdentifier(target.OC_PropertyLookup(0).OC_PropertyKeyName(), "property name")
	if err != nil {
		return err
	}
	change, err := w.changeMatched(target, variable, interfaces.ACTION_TYPE_MODIFY)
	if err != nil {
		return err
	}
	return w.assign(change, target, property, item.OC_Expression())
}

func (w *writeReader) delete(expression parsing.IOC_ExpressionContext) error {
	variable, ok := bareVariable(expression)
	if !ok {
		return unsupportedf(expression, "DELETE of anything but an object", "name a matched object, as in DELETE p")
	}
	if _, seen := w.changeOf[variable]; seen && w.statement.Changes[w.changeOf[variable]].Operation == interfaces.ACTION_TYPE_DELETE {
		return unsupportedf(expression, "deleting an object twice", "%q is already deleted here", variable)
	}
	_, err := w.changeMatched(expression, variable, interfaces.ACTION_TYPE_DELETE)
	return err
}

// bound reports whether a MATCH names variable.
func (w *writeReader) bound(variable string) bool {
	_, matched := w.matched[variable]
	return matched || w.relationships[variable]
}

// changeMatched is the one change the statement makes to an object its MATCH names.
func (w *writeReader) changeMatched(at antlr.ParserRuleContext, variable, operation string) (int, error) {
	if index, ok := w.changeOf[variable]; ok {
		switch w.statement.Changes[index].Operation {
		case operation:
			return index, nil
		case interfaces.ACTION_TYPE_ADD:
			return 0, w.createdHere(at, variable)
		default:
			return 0, unsupportedf(at, "SET and DELETE of one object", "%q is both changed and deleted", variable)
		}
	}
	if err := w.requireMatched(at, variable); err != nil {
		return 0, err
	}
	label := w.matched[variable].Label
	if label == "" {
		return 0, unsupportedf(at, "writing an object of any type", "name the object type of %q in MATCH, as in (%s:object_type)", variable, cypherName(variable))
	}
	return w.change(variable, operation, label), nil
}

func (w *writeReader) createdHere(at antlr.ParserRuleContext, variable string) error {
	return unsupportedf(at, "using an object created in the same statement",
		"%q does not exist until the statement is done; give its values in CREATE", variable)
}

func (w *writeReader) requireMatched(at antlr.ParserRuleContext, variable string) error {
	if w.relationships[variable] {
		return unsupportedf(at, "writing a relationship",
			"%q is a relationship; objects are related by their properties: set those the relation type maps", variable)
	}
	if index, ok := w.changeOf[variable]; ok && w.statement.Changes[index].Operation == interfaces.ACTION_TYPE_ADD {
		return w.createdHere(at, variable)
	}
	if _, ok := w.matched[variable]; !ok {
		return unsupportedf(at, "an object no MATCH names", "%q is not matched", variable)
	}
	return nil
}

func (w *writeReader) change(variable, operation, objectTypeID string) int {
	index := len(w.statement.Changes)
	if variable != "" {
		w.changeOf[variable] = index
	}
	w.statement.Changes = append(w.statement.Changes,
		WriteChange{Operation: operation, ObjectTypeID: objectTypeID, variable: variable, index: index})
	return index
}

// assign gives a property of a change its value.
func (w *writeReader) assign(index int, at antlr.ParserRuleContext, property string, expression parsing.IOC_ExpressionContext) error {
	change := &w.statement.Changes[index]
	if slices.ContainsFunc(change.Values, func(value WriteValue) bool { return value.Property == property }) {
		return unsupportedf(at, "writing a property twice", "%q already has a value here", property)
	}
	value, err := analyzeExpression(expression)
	if err != nil {
		return err
	}
	if err := checkWrittenValue(value); err != nil {
		return err
	}
	written := WriteValue{Property: property, text: sourceText(expression), value: value}
	if parameter, ok := value.(ParameterRef); ok {
		written.parameter = parameter.Name
	} else if err := collectParameterNames(expression, w.computed); err != nil {
		return err
	}
	if properties := expressionProperties(value); len(properties) > 0 {
		for _, read := range properties {
			if err := w.requireMatched(expression, read.Variable); err != nil {
				return err
			}
		}
		written.column = fmt.Sprintf("value_%d_%d", index, len(change.Values))
	}
	change.Values = append(change.Values, written)
	return nil
}

// checkWrittenValue keeps a value to what is written the same way whatever holds the data: a
// constant, a parameter, a property, or arithmetic over them.
func checkWrittenValue(value Expression) error {
	switch node := value.(type) {
	case PropertyRef:
		return nil
	case ParameterRef:
		return refuseWrittenDate(node.Temporal, false, node.Pos)
	case Literal:
		return refuseWrittenDate(node.Temporal, node.Now, node.Pos)
	case Negative:
		return checkWrittenValue(node.Operand)
	case Arithmetic:
		if err := checkWrittenValue(node.Left); err != nil {
			return err
		}
		return checkWrittenValue(node.Right)
	case Aggregate:
		return unsupportedAt(node.Pos, "an aggregate in a value that is written",
			"a value that needs one takes a function that returns the changes")
	default:
		return unsupportedAt(value.expressionPosition(), "this value",
			"a value is a constant, a $parameter, a property of a matched object, or + - * / over them")
	}
}

func refuseWrittenDate(function string, now bool, pos Position) error {
	switch {
	case now:
		return unsupportedAt(pos, function+"() in a value that is written",
			"use a $parameter whose value source is current_time")
	case function != "":
		return unsupportedAt(pos, function+"() in a value that is written", "write the date as text, or pass it as it is")
	}
	return nil
}

// KeyColumn names the column of the read that holds the n-th primary key of the object a change
// or a delete is made to. All of them are null on a row whose OPTIONAL MATCH found no object.
func (c WriteChange) KeyColumn(n int) string { return fmt.Sprintf("key_%d_%d", c.index, n) }

// Read is the query that finds the objects the statement changes and computes the values it takes
// from them, one row per match. It is empty when the statement only creates and reads nothing.
// primaryKeys are those of every object type the statement writes, by ID.
func (w *WriteStatement) Read(primaryKeys map[string][]string) (string, error) {
	var columns []string
	for _, change := range w.Changes {
		keys := primaryKeys[change.ObjectTypeID]
		if len(keys) == 0 {
			return "", fmt.Errorf("the statement writes %q, which is not the ID of an object type with a primary key", change.ObjectTypeID)
		}
		if change.Operation != interfaces.ACTION_TYPE_ADD {
			for n, key := range keys {
				columns = append(columns, fmt.Sprintf("%s.%s AS %s", cypherName(change.variable), cypherName(key), change.KeyColumn(n)))
			}
		}
		for _, value := range change.Values {
			if value.column != "" {
				columns = append(columns, value.text+" AS "+value.column)
			}
		}
	}
	if w.reading == "" {
		return "", nil
	}
	if len(columns) == 0 {
		// Nothing written comes from the objects matched: the read only tells whether there are any.
		columns = []string{"count(*) AS " + matchesColumn}
	}
	return fmt.Sprintf("%s\nRETURN DISTINCT %s\nLIMIT %d", w.reading, strings.Join(columns, ", "), interfaces.CYPHER_MAX_LIMIT), nil
}

// Matched reports whether the read found anything to write for.
func (w *WriteStatement) Matched(rows []map[string]any) bool {
	if len(rows) == 1 {
		if matches, counted := rows[0][matchesColumn]; counted {
			return fmt.Sprint(matches) != "0"
		}
	}
	return len(rows) > 0
}

// Impacts are the object types the statement writes, as the impact contracts of its action.
func (w *WriteStatement) Impacts() []interfaces.ImpactContractItem {
	var impacts []interfaces.ImpactContractItem
	for _, change := range w.Changes {
		index := slices.IndexFunc(impacts, func(item interfaces.ImpactContractItem) bool {
			return item.ObjectTypeID == change.ObjectTypeID && item.ExpectedOperation == change.Operation
		})
		if index < 0 {
			index = len(impacts)
			impacts = append(impacts, interfaces.ImpactContractItem{ObjectTypeID: change.ObjectTypeID, ExpectedOperation: change.Operation})
		}
		for _, value := range change.Values {
			if !slices.Contains(impacts[index].AffectedFields, value.Property) {
				impacts[index].AffectedFields = append(impacts[index].AffectedFields, value.Property)
			}
		}
	}
	return impacts
}

// Of is the value for one row of the read. given is false when the value is a parameter that was
// left out, which leaves the property as it is.
func (v WriteValue) Of(row, parameters map[string]any) (value any, given bool, err error) {
	if v.parameter != "" {
		value, given = parameters[v.parameter]
		return value, given, nil
	}
	if v.column != "" {
		value, given = row[v.column]
		if !given {
			return nil, false, fmt.Errorf("the read returned no column %q", v.column)
		}
	} else {
		planned, _, err := (&planner{parameters: parameters}).planExpression(v.value)
		if err != nil {
			return nil, false, err
		}
		if value, err = evaluateExpression(planned, scope{}); err != nil {
			return nil, false, err
		}
	}
	switch v.value.(type) {
	case Arithmetic, Negative:
		value = roundWritten(value)
	}
	return value, true, nil
}

// roundWritten rounds a computed fraction to writeNumberPlaces. Anything else stays as it is.
func roundWritten(value any) any {
	text := ""
	switch number := value.(type) {
	case json.Number:
		text = number.String()
	case float64:
		text = fmt.Sprint(number)
	case string:
		text = number
	}
	if !strings.ContainsAny(text, ".eE") {
		return value
	}
	exact, ok := new(big.Rat).SetString(text)
	if !ok {
		return value
	}
	rounded := strings.TrimRight(strings.TrimRight(exact.FloatString(writeNumberPlaces), "0"), ".")
	if rounded == "-0" {
		rounded = "0"
	}
	return json.Number(rounded)
}
