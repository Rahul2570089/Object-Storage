package main

import (
	"fmt"
	"os"
	"text/tabwriter"
)

type duStats struct {
	Objects    int
	Compressed int
	Logical    int64 // bytes as uploaded
	Stored     int64 // bytes on the server's disk
}

func summarize(objs []ObjectInfo) duStats {
	var s duStats
	for _, o := range objs {
		s.Objects++
		s.Logical += o.Size
		s.Stored += o.stored()
		if o.Compression != "" {
			s.Compressed++
		}
	}
	return s
}

func (s duStats) ratio() string {
	if s.Stored == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2fx", float64(s.Logical)/float64(s.Stored))
}

func (s duStats) saved() string {
	if s.Logical == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", 100*(1-float64(s.Stored)/float64(s.Logical)))
}

// du reports how much space objects take on the server compared with their
// original size.
func (c *CLI) du(args []string) error {
	if len(args) > 1 {
		return usagef("usage: storage-cli du [bucket[/prefix]]")
	}

	type row struct {
		name string
		stat duStats
	}
	var rows []row
	var total []ObjectInfo

	if len(args) == 0 {
		buckets, err := c.fetchBuckets()
		if err != nil {
			return err
		}
		for _, b := range buckets {
			objs, err := c.fetchObjects(b.Name)
			if err != nil {
				return err
			}
			rows = append(rows, row{b.Name, summarize(objs)})
			total = append(total, objs...)
		}
	} else {
		r, err := parseRemote(args[0])
		if err != nil {
			return err
		}
		objs, err := c.fetchUnder(r)
		if err != nil {
			return err
		}
		rows = append(rows, row{r.String(), summarize(objs)})
		total = objs
	}

	if len(rows) == 0 {
		fmt.Println("No buckets found.")
		return nil
	}
	if len(rows) > 1 {
		rows = append(rows, row{"TOTAL", summarize(total)})
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tOBJECTS\tCOMPRESSED\tLOGICAL SIZE\tSTORED SIZE\tRATIO\tSAVED")
	fmt.Fprintln(w, "----\t-------\t----------\t------------\t-----------\t-----\t-----")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\t%s\t%s\n", r.name, r.stat.Objects, r.stat.Compressed,
			formatSize(r.stat.Logical), formatSize(r.stat.Stored), r.stat.ratio(), r.stat.saved())
	}
	return w.Flush()
}
