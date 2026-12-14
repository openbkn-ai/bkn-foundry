// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package locale

// SpellingHint is the wording of the note that tells the reranker which other spellings a term of
// the question has, as in "(PO, also called Purchase Order)". The wording follows the language of
// the question, not the locale of the request.
type SpellingHint struct {
	Open, Close    string
	AlsoCalled     string
	BetweenNames   string
	BetweenEntries string
}

var (
	SpellingHintZhCN = SpellingHint{
		Open: "（", Close: "）", AlsoCalled: " 又称 ", BetweenNames: "、", BetweenEntries: "；",
	}
	SpellingHintEnUS = SpellingHint{
		Open: " (", Close: ")", AlsoCalled: ", also called ", BetweenNames: ", ", BetweenEntries: "; ",
	}
)
