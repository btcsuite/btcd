// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

/*
Package filterstore keeps the compact filters of a chain in two flat files.

The data file has the filters, one after the other, in the order in which they came.
Nothing in it is ever changed. The index file has a record of fixed size for each
height, with the hash of the block, the place of the filter, the filter hash and the
filter header. So filters can be added in any order and by many goroutines, each is
written once, and those of neighboring blocks are close to each other.

# What a crash leaves

A record proves itself. It has a checksum of its own, one of the filter, and the hash
of the block, which is compared with the chain. A record that doesn't fit is the same
as none, and the filter is built again from the block. So the store needs no log, and
nothing has to reach the disk in the same order as the database of the chain.

Reading all filters at each start would take long. The index file starts with a mark,
the length up to which the data file was durable at some time, and only the filters
after it are read. Two rules make that safe, and formal/tla/filterstore checks them:

  - Sync makes the data durable, then the records, and moves the mark last.
  - Open clears the records whose filters are wrong, and makes that durable before
    anything else is written.

# Settled blocks

Lookups only see blocks below the end of the store. Settle moves the end over records
that are there, as long as they are those of the chain, and computes their filter
headers, which need all filters before. Truncate moves it back in a reorganization,
and changes nothing on disk.
*/
package filterstore
