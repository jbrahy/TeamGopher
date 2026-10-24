# Burrow: a shelf of tested software parts

Burrow is a library of small, reusable pieces of software, each one tested before it is handed out. It exists so that our AI coding system, GopherMind, stops rebuilding the same basic pieces for every new project. Think of a parts shelf in a workshop: you take a part that is known to fit, and you do not machine it again from raw metal.

## The problem

When GopherMind is given a job, it breaks the job into small tasks. Many of those tasks are routine plumbing that nearly every program needs, such as retrying a failed request or checking that a message really came from who it claims. Today the system writes that plumbing fresh each time. That costs time and money, and every new copy can contain a new mistake.

## What Burrow does

Burrow keeps each routine piece as a tested function. Each piece is described in plain, language-neutral terms: what goes in, what comes out, and what can go wrong. From that description Burrow makes a short fingerprint, like a catalog number in a library. Two people who word the same need differently still get the same fingerprint, so they find the same piece.

## How it stays trustworthy

Every piece is run against a set of test cases first, inside a locked-down container (a sealed box that has no internet access and very limited permissions). Only a piece that passes every test is marked verified and given out. A piece that fails is kept on file but never returned.

One caveat: the sealed box protects the machine. It cannot fully stop a piece of code that is written to fake a passing result, so we also rely on how pieces are produced and reviewed.

## Where it stands today

- The Go programming language is supported.
- The first real function, a check that a signed message is authentic, has been stored, tested against 10 cases and verified from start to finish on a small cloud server. A deliberately broken version was caught and rejected, and the good version stayed in place.
- A catalog database holds the descriptions and tested code, with automatic backups every night.

## What is next

Work now under way has two parts. The first is similarity search, so a request worded unlike anything stored can still find a close match, which a local AI model then double-checks. The second is a small web service so GopherMind can ask Burrow for pieces directly.

After that, the plan is to:

- generate and test versions in other programming languages when someone asks for one
- rate how good each test set is
- track which pieces are used most, and by what
- connect GopherMind so it asks Burrow first

Burrow is early. One function is verified, and the rest is design and groundwork.
