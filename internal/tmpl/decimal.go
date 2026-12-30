/*
Copyright 2026 Kubotal

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tmpl

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

const (
	// maxDecimalSigDigits caps floating-point decimal precision at 34 significant
	// digits (IEEE-754 decimal128), preventing big.Int growth while preserving
	// exact decimal semantics for float64 template arithmetic.
	maxDecimalSigDigits = 34
	// maxDecimalAbsExp bounds intermediate scientific exponents so exponent
	// arithmetic stays O(1) and cannot overflow int.
	maxDecimalAbsExp = 1024
)

var (
	bigOne     = big.NewInt(1)
	pow10Table = func() []*big.Int {
		tbl := make([]*big.Int, 2*maxDecimalSigDigits+8)
		ten := big.NewInt(10)
		cur := big.NewInt(1)
		for i := range tbl {
			tbl[i] = new(big.Int).Set(cur)
			cur.Mul(cur, ten)
		}
		return tbl
	}()
)

func pow10Big(n int) *big.Int {
	if n < len(pow10Table) {
		return pow10Table[n]
	}
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

type boundedDecimal struct {
	neg  bool
	mant *big.Int // always >= 0, no trailing base-10 zeros (0 => mant=0, exp=0, neg=false)
	exp  int
}

func boundedDecimalZero() boundedDecimal {
	return boundedDecimal{mant: new(big.Int)}
}

func decimalDigitCount(m *big.Int) int {
	if m.Sign() == 0 {
		return 1
	}
	return len(m.String())
}

func boundedDecimalFromFloat(fnName string, f float64) (boundedDecimal, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return boundedDecimal{}, fmt.Errorf("%s: non-finite operand", fnName)
	}
	if f == 0 {
		return boundedDecimalZero(), nil
	}
	neg := f < 0
	if neg {
		f = -f
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	mantStr, expStr, ok := strings.Cut(s, "e")
	if !ok {
		return boundedDecimal{}, fmt.Errorf("%s: invalid numeric operand", fnName)
	}
	exp, err := strconv.Atoi(expStr)
	if err != nil {
		return boundedDecimal{}, fmt.Errorf("%s: invalid numeric operand", fnName)
	}
	if dot := strings.IndexByte(mantStr, '.'); dot >= 0 {
		exp -= len(mantStr) - dot - 1
		mantStr = mantStr[:dot] + mantStr[dot+1:]
	}
	mant, valid := new(big.Int).SetString(mantStr, 10)
	if !valid {
		return boundedDecimal{}, fmt.Errorf("%s: invalid numeric operand", fnName)
	}
	return normalizeBoundedDecimal(fnName, neg, mant, exp)
}

func normalizeBoundedDecimal(fnName string, neg bool, mant *big.Int, exp int) (boundedDecimal, error) {
	if mant == nil || mant.Sign() == 0 {
		return boundedDecimalZero(), nil
	}
	if digits := decimalDigitCount(mant); digits > maxDecimalSigDigits {
		drop := digits - maxDecimalSigDigits
		scale := pow10Big(drop)
		q, rem := new(big.Int).QuoRem(mant, scale, new(big.Int))
		twiceRem := new(big.Int).Lsh(rem, 1)
		if cmp := twiceRem.Cmp(scale); cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
			q.Add(q, bigOne)
		}
		mant = q
		exp += drop
	}
	s := mant.String()
	tz := 0
	for tz < len(s) && s[len(s)-1-tz] == '0' {
		tz++
	}
	if tz > 0 {
		mant, _ = new(big.Int).SetString(s[:len(s)-tz], 10)
		exp += tz
	}
	sciExp := exp + decimalDigitCount(mant) - 1
	if sciExp > maxDecimalAbsExp {
		return boundedDecimal{}, fmt.Errorf("%s: non-finite result", fnName)
	}
	if sciExp < -maxDecimalAbsExp {
		return boundedDecimalZero(), nil
	}
	return boundedDecimal{neg: neg, mant: mant, exp: exp}, nil
}

func mulBoundedDecimal(fnName string, a, b boundedDecimal) (boundedDecimal, error) {
	if a.mant.Sign() == 0 || b.mant.Sign() == 0 {
		return boundedDecimalZero(), nil
	}
	prod := new(big.Int).Mul(a.mant, b.mant)
	return normalizeBoundedDecimal(fnName, a.neg != b.neg, prod, a.exp+b.exp)
}

func divBoundedDecimal(fnName string, a, b boundedDecimal) (boundedDecimal, error) {
	if b.mant.Sign() == 0 {
		return boundedDecimal{}, fmt.Errorf("%s: division by zero", fnName)
	}
	if a.mant.Sign() == 0 {
		return boundedDecimalZero(), nil
	}
	da := decimalDigitCount(a.mant)
	db := decimalDigitCount(b.mant)
	shift := maxDecimalSigDigits + db - da
	if shift < 0 {
		shift = 0
	}
	scaledA := new(big.Int).Mul(a.mant, pow10Big(shift))
	q, rem := new(big.Int).QuoRem(scaledA, b.mant, new(big.Int))
	if decimalDigitCount(q) > maxDecimalSigDigits {
		// Ensure single half-even rounding directly at maxDecimalSigDigits without double-rounding.
		shift--
		if shift >= 0 {
			scaledA = new(big.Int).Mul(a.mant, pow10Big(shift))
			q, rem = new(big.Int).QuoRem(scaledA, b.mant, new(big.Int))
		} else {
			scaledB := new(big.Int).Mul(b.mant, pow10Big(-shift))
			q, rem = new(big.Int).QuoRem(a.mant, scaledB, new(big.Int))
			twiceRem := new(big.Int).Lsh(rem, 1)
			if cmp := twiceRem.Cmp(scaledB); cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
				q.Add(q, bigOne)
			}
			return normalizeBoundedDecimal(fnName, a.neg != b.neg, q, a.exp-b.exp-shift)
		}
	}
	twiceRem := new(big.Int).Lsh(rem, 1)
	if cmp := twiceRem.Cmp(b.mant); cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
		q.Add(q, bigOne)
	}
	return normalizeBoundedDecimal(fnName, a.neg != b.neg, q, a.exp-b.exp-shift)
}

func (d boundedDecimal) toFloat64(fnName string) (float64, error) {
	if d.mant == nil || d.mant.Sign() == 0 {
		return 0, nil
	}
	var b strings.Builder
	if d.neg {
		b.WriteByte('-')
	}
	b.WriteString(d.mant.String())
	b.WriteByte('e')
	b.WriteString(strconv.Itoa(d.exp))
	f, err := strconv.ParseFloat(b.String(), 64)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%s: non-finite result", fnName)
	}
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, fmt.Errorf("%s: non-finite result", fnName)
	}
	return f, nil
}
