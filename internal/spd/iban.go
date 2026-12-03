// Package spd builds Czech "QR Platba" (Short Payment Descriptor) strings.
package spd

import (
	"fmt"
	"regexp"
	"strings"
)

// fioBankCode is the Czech bank code of Fio banka — every bank_accounts row
// is a Fio account, so a missing IBAN is derived with it.
const fioBankCode = "2010"

// czechAccountPattern matches a Czech domestic account number: an optional
// prefix of up to 6 digits, then up to 10 digits, optionally followed by
// Fio's own bank code.
var czechAccountPattern = regexp.MustCompile(`^(?:(\d{1,6})-)?(\d{2,10})(?:/` + fioBankCode + `)?$`)

// AccountIBAN returns the IBAN to pay into for a bank account: its stored
// IBAN (spaces removed, checksum verified) when set, otherwise one derived
// from the Fio account number.
func AccountIBAN(storedIBAN *string, fioAccountID string) (string, error) {
	if storedIBAN != nil && strings.TrimSpace(*storedIBAN) != "" {
		iban := strings.ToUpper(strings.ReplaceAll(*storedIBAN, " ", ""))
		if !ValidIBAN(iban) {
			return "", fmt.Errorf("stored IBAN %q is not valid", *storedIBAN)
		}
		return iban, nil
	}

	match := czechAccountPattern.FindStringSubmatch(strings.TrimSpace(fioAccountID))
	if match == nil {
		return "", fmt.Errorf("account number %q is not a Czech account number and no IBAN is stored", fioAccountID)
	}
	bban := fioBankCode + fmt.Sprintf("%06s%010s", match[1], match[2])
	return fmt.Sprintf("CZ%02d%s", 98-ibanMod97(bban+"CZ00"), bban), nil
}

// ValidIBAN checks an IBAN's shape and its ISO 13616 mod-97 check digits.
func ValidIBAN(iban string) bool {
	if len(iban) < 15 || len(iban) > 34 {
		return false
	}
	for _, character := range iban {
		if !(character >= '0' && character <= '9' || character >= 'A' && character <= 'Z') {
			return false
		}
	}
	return ibanMod97(iban[4:]+iban[:4]) == 1
}

// ibanMod97 computes the remainder mod 97 of an IBAN-rearranged string,
// letters counting as 10..35, digit by digit so it never overflows.
func ibanMod97(value string) int {
	remainder := 0
	for _, character := range value {
		if character >= 'A' && character <= 'Z' {
			remainder = (remainder*100 + int(character-'A') + 10) % 97
		} else {
			remainder = (remainder*10 + int(character-'0')) % 97
		}
	}
	return remainder
}
