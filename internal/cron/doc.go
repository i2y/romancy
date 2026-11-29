// Package cron parses five-field cron expressions and computes when they
// next fire.
//
// An expression has minute, hour, day-of-month, month, and day-of-week
// fields. Fields may contain '*', numbers, ranges, lists, and steps; month
// and day-of-week names are case-insensitive. Day-of-week 0 and 7 are both
// Sunday. The descriptors @yearly, @annually, @monthly, @weekly, @daily,
// @midnight, and @hourly abbreviate common expressions.
//
// As in Vixie cron, the two day fields are ORed when neither begins with
// '*'; if either begins with '*', they are ANDed.
//
// Next evaluates wall-clock minutes in a caller-supplied location. When a
// backward clock change makes a minute occur twice, only its first occurrence
// fires. When a forward change skips a minute, it fires at the first instant
// after the gap. All matching wall-clock minutes skipped by the same jump
// therefore share one fire instant.
package cron
