package stations

import "unicode/utf8"

// localeCompareEnNumeric compares two strings in English order with numbers by
// value, the comparison SortRoutes uses: negative, zero or positive.
//
// It follows ICU's collation for English (CLDR root order, tertiary strength,
// numeric ordering) and is exact for ASCII strings:
//
//   - control characters other than tab, line feed, vertical tab, form feed and
//     carriage return are ignored;
//   - at the first level, whitespace sorts before punctuation, punctuation
//     before symbols, symbols before numbers, numbers before letters, and
//     letters ignore case;
//   - a run of digits is one number, compared by value ("10" after "9", and
//     "07" equal to "7"); a run longer than 254 digits is cut into numbers of
//     254 digits, as ICU does;
//   - only when two strings are equal at the first level does case decide:
//     the first letter that differs in case wins, lower case first.
//
// Characters outside ASCII are not exact: they sort after "z" in code point
// order (ICU would sort "é" with "e" and "–" with the punctuation). Route IDs
// and line names are ASCII.
func localeCompareEnNumeric(a, b string) int {
	ia, ib := collationIter{s: a}, collationIter{s: b}
	caseDiff := 0
	for {
		ea, oka := ia.next()
		eb, okb := ib.next()
		if !oka || !okb {
			switch {
			case okb:
				return -1 // a is a prefix of b
			case oka:
				return 1
			}
			return caseDiff
		}
		if ea.primary != eb.primary {
			return ea.primary - eb.primary
		}
		if ea.primary == primaryNumber {
			if c := compareDigits(ea.digits, eb.digits); c != 0 {
				return c
			}
		}
		if caseDiff == 0 && ea.upper != eb.upper {
			if eb.upper {
				caseDiff = -1
			} else {
				caseDiff = 1
			}
		}
	}
}

// Primary weights. ASCII punctuation and symbols take 1-38 in the order of
// asciiOrder; then numbers; then letters; then everything that is not ASCII.
const (
	primaryNumber   = 100
	primaryLetter   = 200 // + 0..25
	primaryNonASCII = 1000
)

// CLDR root collation order of the ASCII characters that are neither
// ignorable, digits nor letters (alternate = non-ignorable).
const asciiOrder = "\t\n\v\f\r _-,;:!?.'\"()[]{}@*/\\&#%`^+<=>|~$"

var asciiPrimary = func() (table [utf8.RuneSelf]int) {
	for i := 0; i < len(asciiOrder); i++ {
		table[asciiOrder[i]] = i + 1
	}
	for c := 'a'; c <= 'z'; c++ {
		table[c] = primaryLetter + int(c-'a')
		table[c-'a'+'A'] = primaryLetter + int(c-'a')
	}
	for c := '0'; c <= '9'; c++ {
		table[c] = primaryNumber
	}
	return table // 0: ignorable (the other control characters)
}()

type collationElement struct {
	primary int
	digits  string // a number without leading zeros, for primaryNumber
	upper   bool   // an upper-case letter
}

type collationIter struct {
	s   string
	pos int
}

const maxNumberDigits = 254

func (it *collationIter) next() (collationElement, bool) {
	for it.pos < len(it.s) {
		c := it.s[it.pos]
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(it.s[it.pos:])
			it.pos += size
			return collationElement{primary: primaryNonASCII + int(r)}, true
		}
		primary := asciiPrimary[c]
		switch {
		case primary == 0:
			it.pos++ // ignorable
		case primary == primaryNumber:
			return collationElement{primary: primaryNumber, digits: it.number()}, true
		default:
			it.pos++
			return collationElement{primary: primary, upper: c >= 'A' && c <= 'Z'}, true
		}
	}
	return collationElement{}, false
}

// number reads the next number of the digit run at pos: leading zeros are
// dropped (the last digit of the run stays), then at most 254 digits belong
// to one number (ICU CollationIterator::appendNumericCEs).
func (it *collationIter) number() string {
	end := it.pos
	for end < len(it.s) && it.s[end] >= '0' && it.s[end] <= '9' {
		end++
	}
	start := it.pos
	for start < end-1 && it.s[start] == '0' {
		start++
	}
	stop := min(start+maxNumberDigits, end)
	it.pos = stop
	return it.s[start:stop]
}

// compareDigits compares two numbers written without leading zeros.
func compareDigits(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
