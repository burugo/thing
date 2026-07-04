package thing

import driversSchema "github.com/burugo/thing/drivers/schema"

// Index describes a model-declared database index.
type Index = driversSchema.IndexInfo

// IndexProvider is implemented by models that declare programmatic indexes.
type IndexProvider interface {
	Indexes() []Index
}
