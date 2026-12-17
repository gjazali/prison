# Project Instructions

## Writing and Documentation

- Do not overuse emphasis such as bold or italics. Reserve emphasis only for
  truly important points.
- Use proper headings and paragraphs instead of cramming structured sections or
  full explanations into bullet points.
- Do not use shorthand expressions like `x -> y`, `x + y`, or `x / y` when
  describing things. Write out the relationship in words instead.
- Restrict em-dashes to sentences only. Never use them in titles, headings, or
  labels, and avoid overusing them inside sentences.
- Do not use emojis in code or documentation unless explicitly instructed to.
- Avoid obscure words when describing things unless that word is the only
  accurate way to describe the concept.
- Keep Markdown and plain text documentation strictly within 80 columns in the
  raw file.

## Simple English

These guidelines apply to code comments, docstrings, and user-facing text,
following the spirit of ASD-STE100 Simplified Technical English.

- Write short, direct sentences of at most 25 words, and usually much shorter.
  Keep each sentence to a single idea.
- Use simple tenses and active voice. Avoid the present perfect (write
  "changed" instead of "has changed") and avoid trailing participial clauses
  where an "-ing" verb follows a comma.
- Limit modal verbs to `can`, `will`, and `must`. Never use `should`, `would`,
  `may`, `might`, or `could`.
- Do not use contractions. Keep articles and the word `that` rather than
  omitting them.
- Do not use semicolons or em-dashes, and do not join two clauses with a colon.
  Split into two sentences, or connect them with `because`, `but`, or `so`.
- Keep terminology consistent in prose so each concept uses one word. Write
  `make sure that` in place of `check`, `verify`, `confirm`, `validate`, or
  `ensure`. Write `configuration` in place of `config`, `settings`, or
  `options`. Apply this rule to prose only, never to code identifiers.
- Remove filler words and empty phrases that add no facts, such as `simply`,
  `just`, `already`, `now`, `anyway`, `please`, `actually`, `robust`,
  `seamlessly`, `leverage`, `in order to`, `note that`, and `it is worth
  noting`.
- Choose plain, literal wording. Avoid clever turns of phrase, metaphors, or
  personifying parts of the software (do not write that a program "refuses" or
  that a box "holds" something).
- Avoid formulaic AI phrasing such as "X does nothing", "X rather than Y",
  "X, not Y", "X instead of Y", "X wins", "X takes precedence", "nothing to X",
  and "X answers to Y". Avoid decorative groups of three, stacked
  justifications, and restating the same point. State the plain fact once.
- Avoid addressing the reader in second person when a plain statement works.
  Telling the user which command to run is fine.
- Use American English spelling.

## Code Comments and Docstrings

Docstrings are optional and follow the same rules as regular comments.

- Only add comments that explain things that are not obvious.
- Follow this rule of thumb: if a reasonably experienced developer can
  understand the details by skimming the code, do not add a comment explaining
  them.
- Remove any comment or docstring that adds little value or leaves you unsure,
  including text that restates a symbol name, signature, parameters, return
  values, obvious errors, or a test name.
- Keep a comment only when the code itself cannot convey the information, such
  as a non-obvious reason or tradeoff, a workaround, a security or protocol
  constraint, surprising behavior, or an assumption shared across components.
- Keep comments short, high-level, and ideally one line. Write them in simple
  present tense using very simple English sentences, and follow the Simple
  English section above.
- Describe the code as it exists today. Never mention past versions, recent
  edits, or hypothetical behavior.
- State facts directly in the author's voice without instructional phrasing or
  second person.
- Follow the host language's doc-comment format (for example, start Go doc
  comments with the symbol name).
- Wrap any code mentioned inside comments in backticks, including identifiers,
  literals, file paths, and command-line flags.
- Use asterisks (like Markdown) when emphasizing words inside comments, and
  never use all-caps words for emphasis.
- Do not use decorative character runs such as `------` or `======` as
  dividers, borders, or headers.
- Never modify compiler directives, build tags, or license headers.
- Use `TODO:` sparingly, and only when the needed follow-up work is not already
  obvious from reading the code.

## User-Facing Text

These rules apply to error messages, warnings, logs, CLI output, help text,
prompts, dialogs, and test failure messages.

- Keep text brief and actionable. Include what failed, the relevant value, and
  a command to fix the problem when one exists. Omit background explanations
  unless the user needs them to act.
- Remove low-value informational lines (notes, hints, progress lines, or
  warnings) that add little for the user.
- Structure errors as what happened followed by the fix. For example: "the
  codex inmate changed after approval. Run `prison inmate trust codex`".
- Follow the error style of the language. In Go, begin with a lowercase word
  and omit a trailing period; start any second sentence with a capital letter
  after `". "`.
- Never alter text that machines parse or users type, including command and
  flag names, environment variable names, file names, keys, protocol strings,
  parsed output, and format verbs.
- Whenever user-facing text changes, update the tests that assert on it.
- Follow the Simple English section above.

## Code Style and Naming

- Default to two-space indentation. When files in the project already use a
  different style, match the existing project convention instead.
- Aim to keep source code within 80 columns. Exceed 80 columns only when
  wrapping would make the line harder to read.
- Prefer descriptive, unambiguous names over short, cryptic ones for variables,
  functions, and types. Favor clarity over brevity so readers can tell what
  every identifier refers to without guessing.

## Git Operations

- Only perform read-only Git operations (such as `git status`, `git diff`,
  `git log`, `git show`, and `git blame`).
- Never perform write or state-modifying Git operations (such as `add`,
  `commit`, `push`, `pull`, `merge`, `rebase`, `checkout`, `switch`, `reset`,
  `stash`, or deleting branches) unless explicitly told otherwise. When asked
  explicitly, run only the requested operation.

## Commit Messages

Follow these guidelines whenever writing or suggesting Git commit messages:

- Use [Conventional Commits](https://www.conventionalcommits.org/) for the
  subject line: `<type>(<scope>): <description>` (or `<type>: <description>`
  when no single scope fits).
- Keep the subject line concise (aim for 50 characters or fewer, never exceed
  72 characters) with no trailing period.
- Separate the subject line from the body with a blank line.
- Write the subject and body bullets in simple present tense (imperative mood,
  e.g., `Add`, `Extract`, `Fix`, `Replace`).
- Format the body as `- ` bullet points:
  - Keep each bullet concise and focused on a single change; split bullets
    that describe more than one thing.
  - Avoid verbosity and omit file, class, or function names unless necessary
    for clarity.
  - Wrap body lines at 72 characters, indenting wrapped continuation lines by
    two spaces to align with the bullet text.

### Example

```text
refactor(broker): harden OAuth client and clock

- Use the injected clock when measuring request durations
- Configure dial, TLS, header, and idle timeouts on the OAuth HTTP
  client
- Evict expired and rotated entries from the OAuth token cache
```
