package money_test

import (
	"fmt"

	"github.com/cwanjiru-dev/ledgerd/internal/money"
)

func ExampleParse() {
	a, err := money.Parse("1500.25", "KES")
	if err != nil {
		panic(err)
	}
	fmt.Println(int64(a)) // minor units (cents)
	// Output: 150025
}

func ExampleFormat() {
	fmt.Println(money.Format(150025, "KES"))
	fmt.Println(money.Format(-7, "USD"))
	fmt.Println(money.Format(1200, "JPY"))
	// Output:
	// 1500.25
	// -0.07
	// 1200
}

func ExampleSum() {
	total, err := money.Sum(10000, -2550, 75)
	fmt.Println(money.Format(total, "USD"), err)
	// Output: 75.25 <nil>
}
