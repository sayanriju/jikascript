# Arrays

In standard JavaScript, arrays grow dynamically and can hold mixed types. On microcontrollers, unbounded dynamic growth can fragment memory and cause crashes.

JikaScript introduces **Bounded Arrays**: arrays with a fixed maximum capacity and a mutable logical length.

---

## Declaring an Array

Declare an array by specifying its element type and maximum capacity in brackets:

```javascript
// A bounded array of int32 values, maximum capacity 8
let readings: int32[8] = [21, 23, 25];
```

In this example:
- **Capacity:** Can store up to 8 elements.
- **Initial Length:** Currently holds 3 elements.

Arrays are the one declaration form where the initializer may be empty. An
empty array literal requires the element type and capacity and zero-fills the
array:

```javascript
let queue: uint16[16] = [];
```

Scalar `let`/`const` declarations, by contrast, always require a value (see
[Variables & Types](language/variables-and-types.md)).

---

## Array Methods

You get the convenient methods you know from JavaScript:

```javascript
let queue: int32[8] = [10, 20];
let extra: int32[2] = [30, 40];

queue.push(30);                 // append
queue.pushFront(5);             // prepend
queue.pushAll(extra);           // append every element of extra
const latest = queue.pop();     // remove and return the last element
const first = queue.popFront(); // remove and return the first element
const last = queue.peek();      // read the last element without removing it
const count = queue.length;     // current logical length
const cap = queue.capacity;     // fixed capacity

queue.fill(0);                  // set every logical element to 0
queue.reverse();                // reverse the logical elements in place
const index = queue.indexOf(20);// first matching index, or -1

queue.clear();                  // reset the logical length to zero
```

- `peek()` fails if the array is empty, like `pop()` and `popFront()`.
- `pushFront()` and `popFront()` shift the remaining elements, so they cost
  time proportional to the logical length.
- `pushAll(other)` requires another array with the same element type and fails
  if the combined length would exceed capacity. It is safe to pass the same
  array (`queue.pushAll(queue)`).
- `fill()` and `reverse()` operate on the current logical length.
- `indexOf()` supports numeric and boolean arrays; string and object arrays are rejected.
- `capacity` is the fixed maximum capacity.
- `clear()` resets the logical length without zeroing the backing storage, so it
  is a constant-time operation.

---

## Read-Only Arrays

A `const` array that is never mutated and whose initializer is a compile-time
constant is emitted as read-only data, so the linker places it in flash instead
of SRAM:

```javascript
// Never mutated: stored in flash and costs no RAM.
const table: int32[4] = [10, 20, 30];
const last = table.peek();
```

The compiler promotes an array only when it can prove it is read-only. If the
program writes an element (`table[0] = 1`), calls `push`, `pushFront`, `pushAll`,
`pop`, `popFront`, `clear`, `fill`, or `reverse`, or uses an initializer that is
not a compile-time constant, the array stays in RAM with the mutable API. `let`
arrays always stay mutable.

This matters on parts like the CH32V003: a 256-entry `int32` table consumes
about 1 KB, over half of the 2 KB SRAM, unless it is stored in flash.

Mutable arrays with a compile-time constant initializer store that initializer
in flash and copy it to RAM at startup, so initialization costs no code space.
Empty arrays and arrays with runtime initializers are zero-filled in RAM and
initialized in `main()`.

---

## Safety & Bounds Checking

JikaScript keeps your firmware safe:
- **Capacity Checking:** Calling `push()`, `pushFront()`, or `pushAll()` when the array is full is checked in the generated C.
- **Bounds Checking:** Index access (like `queue[i]`), `pop()`, and `popFront()` are bounds-checked in the generated C.
- **Homogeneous Elements:** Every element must match the declared type.

A failed check calls the generated `jikascript_fail()` helper, which halts the
device in an infinite loop. That is deliberate: on a microcontroller there is no
exception handler or console to report to, so stopping is safer than continuing
with corrupted state. Treat a hang as a bounds violation and fix the logic.

Constant indices are validated at compile time, so `queue[99]` on a
capacity-8 array is a compiler error rather than a runtime halt.

Next: [Control Flow](language/control-flow.md) in JikaScript.
