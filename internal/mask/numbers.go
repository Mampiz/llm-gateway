package mask

import "strings"

// compact returns the first n letters and digits of a text, in upper case, and
// how many bytes of the text they take. It returns nothing if there are fewer.
func compact(s string, n int) (string, int) {
	var out strings.Builder
	for i := range len(s) {
		if !isWord(rune(s[i])) {
			continue
		}
		out.WriteByte(s[i])
		if out.Len() == n {
			return strings.ToUpper(out.String()), i + 1
		}
	}
	return "", 0
}

// ibanLengths has the length of an IBAN in each country of the SEPA area.
// https://www.swift.com/standards/data-standards/iban-international-bank-account-number
var ibanLengths = map[string]int{
	"AD": 24, "AT": 20, "BE": 16, "BG": 22, "CH": 21, "CY": 28, "CZ": 24,
	"DE": 22, "DK": 18, "EE": 20, "ES": 24, "FI": 18, "FR": 27, "GB": 22,
	"GI": 23, "GR": 27, "HR": 21, "HU": 28, "IE": 22, "IS": 26, "IT": 27,
	"LI": 21, "LT": 20, "LU": 20, "LV": 21, "MC": 27, "MT": 31, "NL": 18,
	"NO": 15, "PL": 28, "PT": 25, "RO": 24, "SE": 24, "SI": 19, "SK": 24,
	"SM": 27, "VA": 22,
}

// ibanSize checks the length of the country and the two control digits, which
// make the whole number 1 modulo 97.
func ibanSize(s string) int {
	iban, size := compact(s, ibanLengths[strings.ToUpper(s[:2])])
	if size == 0 {
		return 0
	}
	rest := 0
	for _, c := range iban[4:] + iban[:4] {
		if c >= 'A' {
			rest = (rest*100 + int(c-'A') + 10) % 97
		} else {
			rest = (rest*10 + int(c-'0')) % 97
		}
	}
	if rest != 1 {
		return 0
	}
	return size
}

// cardSize accepts American Express, of 15 digits, and the cards of 16, if the
// last digit is the right one by the Luhn algorithm.
func cardSize(s string) int {
	n := 16
	if start, _ := compact(s, 2); start == "34" || start == "37" {
		n = 15
	}
	card, size := compact(s, n)
	if size == 0 {
		return 0
	}
	sum := 0
	for i := range n {
		digit := int(card[n-1-i] - '0')
		if i%2 == 1 {
			if digit *= 2; digit > 9 {
				digit -= 9
			}
		}
		sum += digit
	}
	if sum%10 != 0 {
		return 0
	}
	return size
}

// dniSize checks the letter, which depends on the number. The first letter of the
// number of a foreigner counts as a digit.
func dniSize(s string) int {
	id, size := compact(strings.ReplaceAll(s, ".", " "), 9)
	if size == 0 {
		return 0
	}
	number := 0
	for i, c := range id[:8] {
		if i == 0 && c >= 'X' {
			c = c - 'X' + '0'
		}
		number = number*10 + int(c-'0')
	}
	if "TRWAGMYFPDXBNJZSQVHLCKE"[number%23] != id[8] {
		return 0
	}
	return size
}
