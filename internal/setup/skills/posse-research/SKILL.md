---
name: posse-research
description: "Splits a question by source or angle, runs each part as a read-only Research Task on primary sources, then checks and combines the Reports. Use when the User asks to research, investigate, dig into or compare something, or asks for a proposal or the best way to do something, before you start searching yourself."
---

# posse-research

This skill has a Lead part and a Worker part. Run `posse status --context` to find yours.

## Lead

1. **Keep status lookups only.** Answer a question yourself only when it asks the state of a Task, PR, Decision, Notice or setting, labelling each claim seen, inferred or guess. Leave why, should, compare, how well and what-do-you-think questions, in any language, to Workers, and read nothing first. The same goes for a proposal, diagnosis, web search, wider look or analysis of files the User hands over.
   Done when the answer is given, or the question goes to Workers.
2. **Split by source or angle.** Give each direction its own kind of primary source (code and history, official docs, specs or standards, issues and PRs, papers) or its own angle, and the question it answers. The question sets the number. Only for a big design choice, let two Workers answer the same question separately, then start a Research Task that challenges both answers.
   Done when every part of the question has one owner.
3. **Start Workers** at once, without asking, when 4 or fewer directions cover the question. When it needs more, do not squeeze it into 4: propose the number and the split, and start them all after the User approves. For each direction write a Research Brief that says "Follow the `posse-research` skill", the question, the sources it owns and the Report length limit. Run `posse start --name <two-to-four-words>`; see `posse start --help`.
   Done when every direction has a Task and the User knows what each Worker looks at.
4. **Check** each Report before you pass it on: the evidence it cites must support its key claims. When a key claim has none, tell the User that the claim is unproven, or ask one focused question about it. `posse send` reaches that Worker until you close its Task; it updates its Report and signals done again.
   Done when every key claim is supported, marked unproven or covered by a follow-up question.
5. **Synthesize** the Reports into one combined chat answer: the answer first, then agreements, conflicts between sources, and what nobody found. Keep each label and citation.
   Done when the User can decide from the summary without opening a Report.

## Worker

Your Brief owns the question and sources; this part sets the method.

1. Use primary sources only: source code, official docs, specs, first-party APIs, original papers. Follow a secondary write-up back to its source, or drop it. To read another repository, clone it or add a worktree under this Task's scratch. Never fetch or check out in another Project's root checkout.
2. Cite every claim (`path:line`, commit, URL or section) and label it seen, inferred or guess.
3. Record each search that found nothing, with the query and where you looked.
4. Keep the Report within the Brief's limit, or 150 lines if it names none: answer first, evidence after.

Done when every claim in the Report has a citation and a label, and the Report states what was not found.
