/*
Package reset provides a validator to validate that your Reset() method on your type
works as intended.

Basic use:

	func TestResetMyType(t *testing.T) {
		if err := Validate[*MyType](fields); err != nil {
			t.Fatalf("TestResetMyType: %s", err)
		}
	}
*/
package reset

import (
	"fmt"
	"reflect"
	"slices"
	"unsafe"
)

// Fields stores options for how to check fields in the struct.
type Fields struct {
	// Ignore says that the field is ignored in a reset. That means that calling Reset()
	// cannot change the value.
	Ignore []string
	// HasValue is a map of fields to default values that occur on a reset. These fields
	// do not get zero values.
	HasValue map[string]any
}

func (f *Fields) validate() error {
	for _, field := range f.Ignore {
		if _, ok := f.HasValue[field]; ok {
			return fmt.Errorf("field(%s) was in Ignore and HasValue", field)
		}
	}
	return nil
}

type structResetter interface {
	Reset()
}

// Validate tests a struct resets its fields according to the rules provided in the Fields argument.
// This does not work if fields are an interface, struct or unsafe.Pointer type, which are left at their zero
// value and so are not checked. You must deal with those yourself and utilize Fields.Ignore.
func Validate[T structResetter](f Fields) error {
	if err := f.validate(); err != nil {
		return err
	}

	var instance T
	ptr := reflect.New(reflect.TypeOf(instance).Elem()).Interface().(T)

	val := reflect.ValueOf(ptr).Elem()
	typ := val.Type()

	// Set non-zero values while skipping ignored fields
	set := make([]reflect.Value, val.NumField())
	for i := 0; i < val.NumField(); i++ {
		field := typ.Field(i)

		fieldValue := val.Field(i)
		if !fieldValue.CanSet() {
			fieldValue = makeWritable(fieldValue)
		}

		// Set field value only if it's not in the Ignore list
		if v, exists := f.HasValue[field.Name]; exists {
			fieldValue.Set(reflect.ValueOf(v))
		} else {
			set[i] = nonZeroValue(field.Type)
			fieldValue.Set(set[i])
		}
	}

	// log.Printf("original value:\n %s", pretty.Sprint(ptr))

	// Call Reset() on the struct instance
	ptr.Reset()

	// log.Printf("reset value:\n %s", pretty.Sprint(ptr))

	// Validate the reset fields
	for i := 0; i < val.NumField(); i++ {
		field := typ.Field(i)
		fieldValue := val.Field(i)
		if !fieldValue.CanSet() {
			fieldValue = makeWritable(fieldValue)
		}

		zeroValue := reflect.Zero(field.Type).Interface()

		// If the field is in Ignore list, it should retain the initial value
		if slices.Contains(f.Ignore, field.Name) {
			if !sameValue(fieldValue, set[i]) {
				return fmt.Errorf("field %s should not have changed but was reset(%v)", field.Name, fieldValue.Interface())
			}
			continue
		}

		// Check if the field should have a specific value
		if expectedValue, exists := f.HasValue[field.Name]; exists {
			if !reflect.DeepEqual(fieldValue.Interface(), expectedValue) {
				return fmt.Errorf("field %s expected to have value %v but got %v", field.Name, expectedValue, fieldValue.Interface())
			}
		} else {
			// Verify if the field was reset to zero value
			if field.Type.Kind() == reflect.Map || field.Type.Kind() == reflect.Slice {
				if !fieldValue.IsNil() {
					return fmt.Errorf("field %s should have been reset to zero value but got %v", field.Name, fieldValue.Interface())
				}
			} else if !reflect.DeepEqual(fieldValue.Interface(), zeroValue) {
				return fmt.Errorf("field %s should have been reset to zero value but got %v", field.Name, fieldValue.Interface())
			}
		}
	}

	return nil
}

// nonZeroValue returns a non-zero value of exactly type t, so named types (type State string) can be set.
// Interface, struct and unsafe.Pointer kinds are returned as their zero value.
func nonZeroValue(t reflect.Type) reflect.Value {
	v := reflect.New(t).Elem()
	switch t.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Complex64, reflect.Complex128:
		v.SetComplex(1)
	case reflect.String:
		v.SetString("nonzero")
	case reflect.Slice:
		v.Set(reflect.MakeSlice(t, 1, 1))
	case reflect.Map:
		v.Set(reflect.MakeMap(t))
	case reflect.Pointer:
		v.Set(reflect.New(t.Elem()))
	case reflect.Chan:
		v.Set(reflect.MakeChan(reflect.ChanOf(reflect.BothDir, t.Elem()), 0))
	case reflect.Func:
		v.Set(reflect.MakeFunc(t, func([]reflect.Value) []reflect.Value {
			out := make([]reflect.Value, t.NumOut())
			for i := range out {
				out[i] = reflect.Zero(t.Out(i))
			}
			return out
		}))
	case reflect.Array:
		if t.Len() > 0 {
			v.Index(0).Set(nonZeroValue(t.Elem()))
		}
	}
	return v
}

// sameValue reports if got is still the value that was set. Reference kinds are compared by identity because
// DeepEqual treats any two non-nil funcs as unequal and two distinct pointers to equal values as equal.
func sameValue(got, set reflect.Value) bool {
	switch got.Kind() {
	case reflect.Func, reflect.Chan, reflect.Map, reflect.Pointer, reflect.UnsafePointer:
		return got.Pointer() == set.Pointer()
	case reflect.Slice:
		return got.Pointer() == set.Pointer() && got.Len() == set.Len()
	}
	return reflect.DeepEqual(got.Interface(), set.Interface())
}

func makeWritable(v reflect.Value) reflect.Value {
	if v.CanSet() {
		return v
	}
	return reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
}
