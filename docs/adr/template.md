# ADR template

Copy this template for a new record. Replace the placeholders, delete the sections the record doesn't need, and keep the four that every record has: Status, Context, Decision, and Consequences.

```markdown
# ADR NNNN: Title

## Status

Accepted | Superseded by ADR MMMM | Deprecated

## Date

YYYY-MM-DD

## Context

Describe the problem and the forces in play: the requirement, the constraints, and the
options that were on the table. Name the code or the specification that shows the problem.

## Decision

State what UCS does, in the present tense, and why this option over the others. Point at
the package or the function that implements the decision, so that the record can be checked
against the code.

## Consequences

What gets easier, what gets harder, and which trade-offs the next change must keep in mind.
Separate the positive from the negative.

## Options considered

One short paragraph per rejected option, with the reason it lost.

## Related

Links to other records, to the pages of this site, and to the specification the decision
answers.
```

## Rules for a record

- One decision per record. If the title needs the word `and`, split it.
- Write the decision as a fact about the code, not as a wish. A record that describes planned behavior says so in Status.
- Keep it short enough to read in two minutes. Link to the reference pages for details.
- Date the record with the day it was written. When the code decided earlier, say so in Context.
- Don't edit an accepted record to reverse it. Write a new one and mark the old `Superseded`.
