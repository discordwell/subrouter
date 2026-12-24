package accounts

import (
	"encoding/json"
	"testing"
)

func TestFlexibleFloat64AcceptsStringAndNumber(t *testing.T) {
	var got struct {
		Number flexibleFloat64 `json:"number"`
		String flexibleFloat64 `json:"string"`
	}
	if err := json.Unmarshal([]byte(`{"number":12.5,"string":"3.75"}`), &got); err != nil {
		t.Fatal(err)
	}
	if float64(got.Number) != 12.5 {
		t.Fatalf("number = %v, want 12.5", got.Number)
	}
	if float64(got.String) != 3.75 {
		t.Fatalf("string = %v, want 3.75", got.String)
	}
}
