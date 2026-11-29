# Bounded Arrays Reference

Bounded arrays are fixed-capacity, homogeneous, static-storage arrays with a
mutable logical length. No heap, no automatic resizing, no mixed types.

---

## Declaration

### With explicit capacity (canonical form)

```javascript
let values: int32[8] = [1, 2, 3]; // capacity 8, length 3
let queue: uint16[16] = [];       // empty array requires explicit type + capacity
```

Rules:
- `T[N]` declares element type `T` and fixed capacity `N`.
- `N` must be a positive integer literal.
- Initializer length may be <= capacity.
- Empty arrays require explicit type and capacity.

### With capacity inference

When no explicit capacity is declared, capacity is inferred from the initializer:

```javascript
let values = [1, 2, 3]; // inferred capacity = 3
```

`var` is not supported. Array declarations are **top-level only**.

---

## Operations

| Operation              | Example                    | Notes                                       |
|------------------------|----------------------------|---------------------------------------------|
| Array literal          | `[10, 20, 30]`             |                                             |
| Indexed read           | `values[i]`                | bounds-checked                              |
| Indexed write          | `values[i] = x`            | bounds-checked                              |
| Length property        | `values.length`            | runtime logical length                      |
| `values.push(x)`       | append                      | capacity-checked                            |
| `values.pushFront(x)`  | prepend                     | capacity-checked; shifts elements right     |
| `values.pushAll(other)`| append another array        | same element type; combined capacity-checked|
| `values.pop()`         | remove & return last       | bounds-checked (empty -> fail)              |
| `values.popFront()`    | remove & return first      | bounds-checked (empty -> fail)              |
| `values.peek()`        | read last without removing | bounds-checked (empty -> fail)              |
| `values.fill(x)`       | set logical elements to x  | operates on current length                  |
| `values.reverse()`     | reverse logical elements   | in place                                    |
| `values.indexOf(x)`    | first index or -1          | numeric/boolean arrays only                 |
| `values.clear()`       | reset logical length to 0   | constant time; storage is not zeroed        |
| `values.capacity`      | fixed capacity             | property, not a method                      |

Example:

```javascript
let readings: int32[8] = [21, 23, 25];
let extra: int32[4] = [27, 29];

readings.push(27);         // length 4
readings.pushFront(19);    // length 5, 19 at the front
readings.pushAll(extra);   // length 7, appends 27 and 29
const latest = readings.pop(); // returns 29, length 6
const first = readings.popFront(); // returns 19, length 5
const last = readings.peek();  // returns 27, length stays 5
const count = readings.length; // 5
const cap = readings.capacity; // 8
readings[0] = latest;      // write at index 0
const head = readings[0];  // read at index 0
readings.fill(0);          // set the 5 logical elements to 0
readings.reverse();        // reverse the 5 logical elements
const index = readings.indexOf(0); // first matching index, or -1
readings.clear();          // length 0
```

---

## Not supported

- Sparse arrays
- Mixed-type arrays
- Automatic resizing
- Prototype behavior
- `shift()` / `unshift()` aliases (use `popFront()` / `pushFront()`)
- Array-literal reassignment (rebinding an array variable to a new literal)

---

## Safety and failure semantics

The compiler rejects statically provable invalid cases:
- Initializer length above declared capacity.
- Literal index out of bounds.
- `pushAll()` with a non-array argument or a different element type.

For runtime-invalid operations, generated C fails predictably via a minimal
**fail-fast trap** (a non-returning infinite loop `jikascript_fail()`):

- `push()` or `pushFront()` on a full array.
- `pushAll()` when the combined length exceeds capacity.
- `pop()` or `popFront()` on an empty array.
- Read with invalid index.
- Write with invalid index.

This avoids undefined behavior and out-of-bounds memory access without
introducing exceptions or heap-based error systems.

---

## Generated C shape (conceptual)

A bounded array lowers to a C struct with the element buffer, the runtime
length, and the fixed capacity:

```c
typedef struct {
    uint32_t length;
    uint32_t capacity;
    int32_t data[8];
} jikascript_array_int32_t;
```

Methods (`push`, `pop`, `peek`, `fill`, `reverse`, `indexOf`, `clear`, indexed
access) become bounds/capacity-checked helper calls in the generated C.

### Memory placement

A top-level `const` array whose initializer is a compile-time constant and that
is never written (`[i] =`, `push`, `pop`, `clear`, `fill`, `reverse`) is emitted
as `static const`, so the linker places it in flash instead of SRAM. Only the
read-only helpers the program uses (`get`, `peek`, `indexOf`) are emitted.

A 256-entry `int32` table therefore costs zero bytes of the CH32V003's 2 KB
SRAM. Any mutation or a non-constant initializer keeps the array in RAM with
the full mutable helper set.

Mutable arrays with a compile-time constant initializer emit that initializer
in the declaration. The linker stores it in flash and the startup code copies
it to RAM, so initialization costs no code space. Empty arrays and arrays with
runtime initializers are zero-filled in RAM and initialized in `main()`.
