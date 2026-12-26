package boot

import (
	"net/http"

	"github.com/mirairoad/howl-go/core/app"
	region "github.com/mirairoad/howl-go/examples/toy_app/client/pages/dashboard/metrics/region.dyn"
	apistore "github.com/mirairoad/howl-go/examples/toy_app/server/apis/store"
)

// loaders is what the pages with a Data argument draw, one function per page.
// The type each returns is what joins it to its page, so there is no path here
// to keep in step with the file tree.
func loaders() []app.Loader {
	return []app.Loader{
		app.Load(func(r *http.Request) (d region.Data, err error) {
			rows := apistore.Metrics().Rows
			d.Rank, d.Of = 1, len(rows)
			for _, row := range rows {
				if row.Name == r.PathValue("region") {
					d.Region = row
				}
			}
			if d.Region.Name == "" {
				return d, app.ErrNotFound
			}
			for _, row := range rows {
				if row.Value > d.Region.Value {
					d.Rank++
				}
			}
			return d, nil
		}),
	}
}
