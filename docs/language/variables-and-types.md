# Variables & Types

JikaScript gives you the expressive flexibility of JavaScript declarations with the rock-solid type safety of C.

---

## Declaring Variables: `const` and `let`

Just like in modern JavaScript, use `const` for values that won't change, and `let` for variables you intend to reassign:

```javascript
const maxRetries = 3;
let currentAttempt = 0;

currentAttempt = currentAttempt + 1;
```

---

## Initializers Are Required

Unlike JavaScript, JikaScript does not allow a declaration without a value. A
binding's type comes from its initializer or its annotation, and an annotation
alone does not provide a value:

```javascript
let myNum;        // error: expected '=' in declaration
let count: int32; // error: same — the annotation gives the type, not a value

let total: int32 = 0; // ok: explicit type and value
let other = 0;        // ok: type inferred as int32
```

`const` follows the same rule. There is no `undefined`-style
declaration-without-value form.

If you need a variable before its real value is known, initialize it to a
placeholder and assign the real value later:

```javascript
let myNum: int32 = 0;

task("tick", 1000, () => {
    myNum = 5;
});
```

Remember that `0` is a valid value, so it cannot distinguish "not set yet" from
"set to zero". When that distinction matters — for example, a sensor reading
shown on a display — track validity explicitly with a flag or a record:

```javascript
const reading = { value: 0, valid: false };

task("ui", 1000, () => {
    // `sensor` is an i2c object created with i2c("PC2", "PC1").
    let raw = sensor.read(0x48, 0x00);
    if (raw >= 0) {
        reading.value = raw;
        reading.valid = true;
    }
    if (reading.valid) {
        printf("value=%d\n", reading.value);
    } else {
        printf("--\n");
    }
});
```

Arrays are the exception: an empty array literal is allowed and zero-fills the
array (`let queue: uint16[16] = [];`). See [Arrays](language/arrays.md).

---

## Reserved Names and Keywords

A small set of words are reserved in JikaScript and cannot be used as variable names, property names, or function names.

These include language keywords such as `let`, `const`, `function`, `return`, `if`, `else`, the embedded-scheduler names `task`, `scheduler`, `pin`, and `start`, and built-in helpers such as `millis`, `printf`, `debugRead`, and `abs`.

This is intentional: `task(...)` is the task declaration syntax, and `scheduler.start()` is the scheduler invocation syntax, not a normal identifier you can repurpose.

```javascript
let task = 1;          // invalid: `task` is reserved
const scheduler = 5;   // invalid: `scheduler` is reserved
let myTask = 1;        // valid
let schedulerState = 5; // valid
```

If you're learning the language, this is worth remembering early. See [Reserved Keywords](language/reserved-keywords.md) for a fuller reference.

---

## Automatic Type Inference

Most of the time, you don't even need to write type annotations! JikaScript automatically infers the types from your values and maps them directly to efficient C primitives:

```javascript
let sensorName = "DHT22";  // Inferred as string (const char *)
let isReady = true;        // Inferred as boolean (bool)
let reading = 42;          // Inferred as int32_t
let voltage = 3.3;         // Inferred as float
```

---

## Explicit Type Annotations

When you're building firmware, exact bit-widths matter (for registers, memory packing, or hardware protocols). JikaScript lets you specify explicit types using TypeScript-style annotations:

```javascript
let dutyCycle: uint8 = 128;      // maps to uint8_t
let offset: int16 = -500;        // maps to int16_t
let counter: uint32 = 100000;    // maps to uint32_t
let tempCelsius: float32 = 24.5; // maps to float
```

Supported primitive types:
- **Integers:** `int8`, `uint8`, `int16`, `uint16`, `int32`, `uint32`
- **Floats:** `float32`
- **Others:** `boolean`, `string`

---

## Strings

Strings are immutable, statically allocated values:

```javascript
const message = "Hello";
let n = message.length; // runtime strlen()
let m = "abc".length;   // compile-time constant 3
```

`==`, `===`, `!=`, and `!==` compare string contents with `strcmp`, not
pointers. `.length` returns the number of bytes, and `.charAt(index)` returns
the byte at `index` or `-1` when out of range.

---

## Numeric Literals

Integer literals may be decimal or hexadecimal:

```javascript
let mask: uint32 = 0xFFFFFFFF;
let flags: uint8 = 0xFF;
let value = 0x10; // inferred int32
```

Hexadecimal literals use the `0x` or `0X` prefix and default to `int32`, just
like decimal literals. A value above `INT32_MAX` needs an explicit unsigned
annotation, as shown above. Hexadecimal floating-point literals are not
supported.

---

## Numeric Ranges and Overflow

Each explicit integer annotation maps to the corresponding fixed-width C type. The accepted range is:

| Type | Range |
| --- | --- |
| `int8` | -128 to 127 |
| `uint8` | 0 to 255 |
| `int16` | -32768 to 32767 |
| `uint16` | 0 to 65535 |
| `int32` | -2147483648 to 2147483647 |
| `uint32` | 0 to 4294967295 |
| `float32` | IEEE-754 single precision |

Rules:

- An integer literal defaults to `int32`. When it is assigned to a different
  integer annotation, its value must fit that annotation's range. A literal
  that does not fit its resolved integer type is a compile-time error; the
  compiler does not silently narrow or overflow it.
- `number` lowers to `float32` so that both integer and fractional values are
  representable without narrowing.
- Runtime arithmetic uses the C integer promotion and overflow rules of the
  target. The compiler does not insert runtime overflow checks, so signed
  overflow is undefined and unsigned arithmetic wraps modulo the type width.
- Numeric-to-numeric comparisons are allowed and follow C's usual arithmetic
  conversions. Comparisons between numeric and non-numeric values (for
  example `number` and `string`) are rejected at compile time.

---

## Strict Equality: No JavaScript Coercion Surprises! 🚫

One of the trickiest parts of standard JavaScript is implicit type coercion (like `"5" == 5`). 

In JikaScript, **safety comes first**:
- `==` and `===` both perform **strict equality checks**.
- Comparing values of different types (like a `number` to a `string`) is caught at **compile time** with an error!

```javascript
let count = 5;

if (count == 5) {
    // Works as expected!
}

// Compile error! Mixed-type comparisons are rejected:
// if (count == "5") { ... }
```

Next, let's explore how [Functions](language/functions.md) work in JikaScript!
