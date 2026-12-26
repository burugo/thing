# Thing ORM 使用指南

本文基于 `Thing ORM Usage Guide` 项目规则整理，作为日常开发时的主入口。README 只保留快速开始；模型定义、查询、缓存利用率和复杂场景建议都放在这里。

## 核心定位

Thing 适合高频 CRUD、按 ID 读取、分页列表、轻量关系预加载，以及需要自动缓存失效的业务系统。

它不试图覆盖所有 SQL 能力。复杂报表、临时分析、数据库特有语法、重 JOIN 查询可以走 raw SQL，但这类读取不应该假设能复用 Thing 的模型缓存和列表缓存。

## 安装

```bash
go get github.com/burugo/thing
```

## 配置

### 创建数据库适配器

```go
import "github.com/burugo/thing/drivers/db/sqlite"

db, err := sqlite.NewSQLiteAdapter("app.db")
if err != nil {
	log.Fatal(err)
}
```

驱动构造器返回公开的 `thing.DBAdapter` 接口。业务代码应依赖这个接口，而不是依赖各驱动的具体 adapter 或 transaction 结构体。

MySQL 和 PostgreSQL 使用对应 driver：

```go
// "github.com/burugo/thing/drivers/db/mysql"
// "github.com/burugo/thing/drivers/db/postgres"
```

### 配置缓存

`thing.New`、`thing.Configure` 或 `thing.ConfigureWithConfig` 的 cache 参数传 `nil` 时，Thing 会使用内置内存缓存。生产或多实例部署通常使用 Redis。

```go
import (
	"github.com/redis/go-redis/v9"
	redisCache "github.com/burugo/thing/drivers/cache/redis"
)

rdb := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
cacheClient, err := redisCache.NewClient(rdb, nil)
if err != nil {
	log.Fatal(err)
}
```

### 创建模型入口

推荐显式创建每个模型的 `Thing` 实例：

```go
users, err := thing.New[*User](db, cacheClient)
if err != nil {
	log.Fatal(err)
}
```

也可以在小项目中使用全局配置：

```go
if err := thing.Configure(db, cacheClient); err != nil {
	log.Fatal(err)
}

users, err := thing.Use[*User]()
```

如果希望集中配置缓存 TTL 或日志，可以使用 `ConfigureWithConfig`：

```go
if err := thing.ConfigureWithConfig(thing.Config{
	DB:       db,
	Cache:    cacheClient, // nil 表示使用内置 local cache
	TTL:      8 * time.Hour,
	LogLevel: thing.LogWarn,
}); err != nil {
	log.Fatal(err)
}
```

### 日志

Thing 使用自己的 logger，不直接依赖进程级标准 logger。默认级别偏向 warning。SQL 语句只会在 `thing.LogDebug` 下输出；参数值不会被打印，只显示 `arg_count`，SQLite DSN 也不会被打印。

```go
thing.SetLogLevel(thing.LogDebug)
thing.SetLogOutput(os.Stdout)

// 也可以传入实现 Printf(format string, args ...interface{}) 的自定义 logger。
thing.SetLogger(log.New(os.Stdout, "thing ", log.LstdFlags))
```

使用 `thing.LogSilent` 可关闭 Thing 日志；也可以向 `SetLogger` / `SetLogOutput` 传 `nil`。

## 模型定义

模型通常嵌入 `thing.BaseModel`，并用 `db` tag 声明列名、索引和唯一约束。

```go
type User struct {
	thing.BaseModel
	Name  string `db:"name,index"`
	Email string `db:"email,unique"`
	Age   int    `db:"age,default:18"`
}

func (u *User) TableName() string { return "users" }
```

规则：

- `thing.BaseModel` 提供 `ID`、`CreatedAt`、`UpdatedAt`、`Deleted`。
- `db:"name"` 显式映射列名；省略时会把 Go 字段名转成 snake_case。
- `db:"-"` 表示该字段不是本表列，关系字段必须加。
- 索引声明放在 `db` tag：`index`、`unique`、`index:idx_name`、`unique:uq_name`。
- `thing` tag 只用于关系声明，不用于索引。

复合索引示例：

```go
type Account struct {
	thing.BaseModel
	TenantID int64  `db:"tenant_id,index:idx_tenant_email"`
	Email    string `db:"email,index:idx_tenant_email"`
	KeyA     string `db:"key_a,unique:uq_pair"`
	KeyB     string `db:"key_b,unique:uq_pair"`
}
```

程序化索引通过实现 `thing.IndexProvider` 声明。`thing.Index` 是公开的索引元数据类型：

```go
func (Account) Indexes() []thing.Index {
	return []thing.Index{
		{Name: "idx_active_tenant", Columns: []string{"tenant_id"}, Where: "deleted = false"},
	}
}
```

## Migration

`AutoMigrate` 使用全局 DB 配置，因此先调用 `thing.Configure`：

```go
if err := thing.Configure(db, cacheClient); err != nil {
	log.Fatal(err)
}

if err := thing.AutoMigrate(&User{}); err != nil {
	log.Fatal(err)
}
```

多个模型可以一起迁移：

```go
if err := thing.AutoMigrate(&User{}, &Post{}); err != nil {
	log.Fatal(err)
}
```

默认情况下，`AutoMigrate` 不会执行 `DROP COLUMN`，除非设置包级变量 `thing.AllowDropColumn`。如果需要每次调用单独控制，或需要显式 context 取消，请使用 `AutoMigrateWithOptions`：

```go
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()

err := thing.AutoMigrateWithOptions(ctx, thing.AutoMigrateOptions{
	AllowDropColumn: false,
}, &User{}, &Post{})
```

`ctx` 不能为 nil。SQLite 类型变更如果需要重建表，Thing 会生成手工迁移注释，而不是生成不安全的 `ALTER COLUMN TYPE` SQL。

## 基础 CRUD

```go
user := &User{Name: "Alice", Email: "alice@example.com"}

// Create or update
if err := users.Save(user); err != nil {
	log.Fatal(err)
}

// 在一个事务里创建或更新多条记录
batch := []*User{
	{Name: "Bob", Email: "bob@example.com"},
	{Name: "Carol", Email: "carol@example.com"},
}
err := users.SaveMany(batch)

// Cached single read
found, err := users.ByID(user.ID)

// Cached batch read
userMap, err := users.ByIDs([]int64{user.ID})

// Soft delete: set deleted=true and update updated_at
err = users.SoftDelete(user)

// Hard delete
err = users.Delete(user)

// 在一个事务里硬删除多条记录
err = users.DeleteMany(batch)
```

优先使用 `ByID` / `ByIDs` 读取实体。它们是模型缓存的主路径，比散落的 `SELECT *` 更容易复用缓存。

错误语义：`ByID` 仅在记录确实不存在时返回 `common.ErrNotFound`；`ByIDs` 会正常省略不存在的 ID。当数据库批量读取（含任意后续批次）或 `Preload` 失败时，`ByID`、`ByIDs`、`Fetch` 和关联加载会立即向上传播可 `errors.Is`/`errors.As` 的包装错误，不返回残缺结果或空列表，也不对失败或未执行的批次写入负缓存（`NoneResult`）。缓存读取错误仍按降级处理并回退数据库；错误日志仅记录表名、批次范围与 ID 数量，不输出原始参数值。

`SaveMany` 和 `DeleteMany` 保持普通 Thing 写入的生命周期行为，但会把数据库写入合并到一个事务里。模型缓存和 query cache 只会在事务提交后更新或失效。`SaveMany` 在单事务内按输入顺序逐行执行（两条及以上时懒加载复用预编译 `INSERT` 与预解析字段索引，PostgreSQL 走 `INSERT ... RETURNING` 单行取回），既不依赖 SQLite/PostgreSQL 无正式顺序保证的多行 `RETURNING`，也不假定 MySQL 自增 ID 连续，同时完整保留重复对象指针语义、混合增改顺序与 Hook 可见性。

## 事务

跨模型写入请使用 `thing.Transaction`。通过 `thing.UseTx` 创建的模型入口会绑定到同一个事务；它们产生的缓存更新与失效只会在提交成功后执行。回调返回 error 或 panic 时会回滚，且不会触碰缓存。

```go
err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
	users, err := thing.UseTx[*User](tx)
	if err != nil {
		return err
	}
	books, err := thing.UseTx[*Book](tx)
	if err != nil {
		return err
	}

	user := &User{Name: "Alice"}
	if err := users.Save(user); err != nil {
		return err
	}
	return books.Save(&Book{UserID: user.ID, Title: "Guide"})
})
```

事务内如果使用 raw SQL 写入，必须对每张被修改的表调用 `tx.Touch("table_name")`，这样 Thing 才能在提交后做表级缓存失效：

```go
err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
	if _, err := tx.Exec("DELETE FROM thread_labels WHERE thread_id = ?", threadID); err != nil {
		return err
	}
	tx.Touch("thread_labels")
	return nil
})
```

V1 不支持嵌套 `Transaction`。事务内读取会绕过共享缓存并使用当前事务 executor，以保证未提交数据可见；`ByIDs` 与 `Fetch` 会在事务 executor 上按去重主键分批执行 `IN` 查询（默认每批 `ByIDBatchSize = 100`），避免逐条 `ByID` 的 N+1 开销，`CountPrecise` 在自定义 `KeepItem` 模型下也会基于事务 executor 精确统计。事务内 `ByIDs` 不执行跨全局连接/共享缓存的 `Preload`。

并发缓存一致性边界：在**单进程**内，Thing 通过固定条带的按键 `epoch/active` 保护和表级读回填屏障，防止并发事务提交后迟到写回覆盖较新提交或已删除记录（冲突时退化为失效而非旧值覆盖），并防止读回填覆盖较新模型或列表失效，且不对不同键施加全局写锁。在**多实例部署**（如共享 Redis）下，该保护仅作用于本进程，跨实例并发写回顺序仍需依赖业务串行化、短 TTL 或外部版本控制。

事务内快照复用：在默认具备快照/可串行化隔离的 SQLite 事务内，Thing 会在 `TxSession` 中保留与调用方对象隔离的字段级深拷贝快照，`ByID` / `ByIDs` / `Save` / `SaveMany` 后再次更新同一行可跳过重复的 `getOriginalForSave` 查询；`Delete` 会移除快照，`tx.Exec` 会清空全事务快照，`tx.Touch` 会清空指定表快照。若同一事务内的数据库触发器或外键级联会修改其他行，请调用 `tx.Touch("table_name")` 清除受影响表的缓存快照。PostgreSQL（默认 `READ COMMITTED`）和 MySQL（InnoDB 更新当前读）保守维持数据库回读，确保变更检测与缓存失效正确。

## 测试缓存行为

测试替身请使用 `github.com/burugo/thing/thingtest`：

- `thingtest.NewNoOpCache()` 用于明确禁用缓存：所有读返回 `common.ErrNotFound`，写入是 no-op，锁总是获取成功。
- `thingtest.NewMockCache()` 是带真实内存存储和计数器的 mock，可通过 `Counters` / `CounterSnapshot()`、`Reset()` / `ResetCounters()` 做断言。
- `thingtest.ResetListeners()` 用于在测试之间清空生命周期监听器。root 包不再暴露 listener reset helper。

需要生产级缓存路径覆盖时优先用内置 local cache；需要稳定断言缓存调用时使用 `thingtest.MockCache`。

## 查询

Thing 的查询返回 `*CachedResult[T]`，延迟到 `Fetch`、`First`、`All`、`Count` 时执行。

```go
result := users.Query(thing.QueryParams{
	Where: "age > ? AND status = ?",
	Args:  []interface{}{18, "active"},
	Order: "id DESC",
})

page, err := result.Fetch(0, 20)
count, err := result.Count()
first, err := result.First()
all, err := result.All()
```

链式写法：

```go
page, err := users.
	Where("age > ?", 18).
	Order("id DESC").
	Fetch(0, 20)
```

默认查询会排除软删除记录。需要包含软删除记录时：

```go
page, err := users.
	Where("email = ?", email).
	WithDeleted().
	Fetch(0, 10)
```

## 关系和预加载

关系字段使用 `thing` tag，并且必须 `db:"-"`。

```go
type User struct {
	thing.BaseModel
	Name  string  `db:"name"`
	Books []*Book `thing:"hasMany;fk:user_id;model:Book" db:"-"`
}

type Book struct {
	thing.BaseModel
	UserID int64 `db:"user_id,index"`
	Title  string `db:"title"`
	User   *User  `thing:"belongsTo;fk:user_id;model:User" db:"-"`
}
```

预加载：

```go
usersWithBooks, err := users.
	Where("id IN (?)", []int64{1, 2, 3}).
	Preload("Books").
	Fetch(0, 3)
```

多对多关系通过 join table：

```go
type User struct {
	thing.BaseModel
	Roles []*Role `thing:"manyToMany;model:Role;joinTable:user_roles;joinLocalKey:user_id;joinRelatedKey:role_id" db:"-"`
}
```

## 提高缓存利用率

这一节是使用 Thing 时最重要的性能习惯。

### 理解缓存路径

Thing 主要缓存两类数据：

- 模型缓存：`ByID` / `ByIDs` 按主键缓存单个模型。
- 查询缓存：`Fetch` 缓存列表 ID，`Count` 缓存计数。

列表查询命中后，Thing 会拿缓存里的 ID 再走模型读取路径，所以同一个模型可以在多个列表之间复用。

因此，高缓存命中率的关键不是写出一个巨大的 SQL，而是让业务读取回到这条路径：

```text
查询列表 ID -> ByIDs/模型缓存 -> 组装结果
```

自动高基数查询准入（无需额外 API）：Thing 按归一化查询模板（表名、`IncludeDeleted`、`Order` 及将参数与字面量归一化后的 `Where`）统计不同查询键的基数。低基数常规查询（范围模板 ≤ 16、等值模板 ≤ 64）保持首次命中即缓存；高基数/游标模板自动切换为二次命中准入（Doorkeeper 512 容量）并受单模板活跃注册上限（256，满额只拒新不淘汰旧项；并发未命中下为软上限）保护。未准入的一次性游标只跳过列表/计数查询缓存和 `GlobalCacheIndex` 注册，仍通过 `ByIDs` 复用并预热模型缓存；查询缓存被写入失效、显式失效或本地过期删除时会立即从索引注销。注意：Redis 服务端 TTL 自然过期不会触发进程内 `DeregisterQuery`，相关配额会在写入失效或调用 `InvalidateQueryCaches`/`InvalidateTableCaches` 时回收。

### 优先查 ID 列表，再用 ByIDs

如果业务已经有 ID 列表，直接使用：

```go
ids := []int64{1, 2, 3}
userMap, err := users.ByIDs(ids)
```

如果 ID 来自另一个表，先查询那张表的模型，再回到主模型：

```go
labels, err := threadLabels.
	Where("user_id = ? AND label = ?", userID, label).
	Fetch(0, 100)
if err != nil {
	return err
}

threadIDs := make([]int64, 0, len(labels))
for _, item := range labels {
	threadIDs = append(threadIDs, item.ThreadID)
}

threadsPage, err := threads.
	Where("id IN (?)", threadIDs).
	Order("updated_at DESC").
	Fetch(0, len(threadIDs))
```

这样两段查询都仍然是 Thing 能理解的模型查询，能复用各自的列表缓存、计数缓存和模型缓存。

如果 Thing 无法在内存中重演某个 WHERE 子句用于缓存失效，会针对相同表和 WHERE 形状输出一次 WARN，并退化为表级粗失效。推荐使用 `AND` 连接的简单谓词（`=`、`!=`、比较、`LIKE`、`IN`）和 `id IN (?)`；避免在可缓存模型查询里使用函数调用、子查询和复杂 SQL。

### 少用 SELECT *，多用 Thing 的读取入口

不推荐在业务路径里频繁这样写：

```go
var rows []*Thread
err := db.Select(ctx, &rows, `
	SELECT *
	FROM threads
	WHERE user_id = ?
	ORDER BY updated_at DESC
`, userID)
```

更推荐：

```go
rows, err := threads.
	Where("user_id = ?", userID).
	Order("updated_at DESC").
	Fetch(0, 50)
```

理由：raw `SELECT *` 直接绕开模型缓存和查询缓存。即使 SQL 很快，应用层也失去了跨请求、跨列表复用同一批模型的机会。

### 尽量不要把 JOIN 放进缓存路径

Thing 的缓存失效围绕“某个模型表的字段变化”工作。`JOIN`、`EXISTS`、子查询通常同时依赖多张表，失效边界更复杂，也更难让模型缓存复用。

不推荐：

```go
threads.Where(`
	EXISTS (
		SELECT 1
		FROM thread_labels
		WHERE thread_labels.thread_id = threads.id
		  AND thread_labels.label = ?
	)
`, label).Fetch(0, 50)
```

推荐拆成两步：

```go
labels, err := threadLabels.Where("label = ?", label).Fetch(0, 100)
// collect threadIDs...
threads, err := threadThing.Where("id IN (?)", threadIDs).Fetch(0, len(threadIDs))
```

如果确实是报表、聚合、后台一次性任务，使用 raw SQL 没问题；只是要把它视为非 Thing 缓存路径。

### `IN` 优先写 `IN (?)` + slice

推荐：

```go
threads.Where("id IN (?)", []int64{1, 2, 3}).Fetch(0, 3)
```

Thing 会在 SQL 构建阶段把 slice 展开成数据库需要的占位符。空 slice 会变成 `IN (NULL)`，安全地匹配不到记录。

即使当前 matcher 能处理部分手写展开形式，也不建议业务代码手写：

```go
threads.Where("id IN (?, ?, ?)", 1, 2, 3)
```

`IN (?)` + slice 更稳定，也能避免动态拼接 SQL 时的占位符和参数数量错误。

### 保持 WHERE 可解析

缓存失效会解析已缓存查询的 `WHERE` 条件。尽量使用模型字段上的简单条件：

- `=`, `!=`, `<>`
- `>`, `<`, `>=`, `<=`
- `LIKE`, `NOT LIKE`
- `IN`, `NOT IN`
- `AND`, `OR`, 括号
- `true`, `false`, `NULL` 这类字面量

尽量避免把函数、表达式、子查询放进缓存查询：

```go
// 不利于缓存失效定位
users.Where("LOWER(email) = ?", normalizedEmail)
```

更推荐把可查询值落成普通列：

```go
users.Where("email_normalized = ?", normalizedEmail)
```

如果确实使用了 Thing 无法解析的条件，Thing 会偏向安全：相关写入时删除对应 query cache，避免返回脏缓存。代价是缓存命中率下降。

### 排序字段要稳定

列表缓存不仅和 `WHERE` 有关，也和 `ORDER BY` 有关。常见写法：

```go
threads.
	Where("user_id = ?", userID).
	Order("updated_at DESC, id DESC").
	Fetch(0, 50)
```

当 `updated_at` 或 `id` 影响排序时，相关更新会触发列表缓存失效。排序表达式越复杂，越容易退化成保守失效。

### 用 KeepItem 表达复杂可见性

有些业务不适合全部写进 SQL，比如帖子列表中“用户隐藏了帖子”“权限策略很复杂”等。可以在模型上通过 `KeepItem()` 做最终过滤。

Thing 的列表加载会允许多取一批 ID，再通过 `KeepItem()` 过滤，保证业务可见性逻辑能集中在模型层。

适合放进 `KeepItem()` 的逻辑：

- 软删除或业务隐藏状态
- 不适合反复拼进 SQL 的可见性判断
- 需要和模型方法保持一致的最终过滤

如果某个条件简单、稳定、经常用于列表入口，仍然建议落成普通列并写入 `WHERE`，这样缓存候选集合更小。

#### 重写 KeepItem 时必须声明 KeepItemFields

Thing 的自动缓存失效是按**每个查询 `WHERE`/`ORDER` 用到的列**来定位受影响的 list/count 缓存的。框架已经对 `deleted` 做了特殊处理。但一个**自定义**的 KeepItem 字段（如 `hidden`）默认只被当成普通列：如果它没出现在某个查询的 `WHERE` 里，修改它就不会让该查询的缓存失效，缓存就会变脏。

为弥补这个缺口，重写了 `KeepItem()` 的模型**必须**同时重写 `KeepItemFields()`，声明其可见性逻辑依赖的 DB 列（`deleted` 除外）：

```go
func (p *Post) KeepItem() bool          { return !p.Deleted && !p.Hidden }
func (p *Post) KeepItemFields() []string { return []string{"hidden"} }
```

这样通过 `Save()` 修改 `hidden` 时，相关的 list/count 缓存会被自动失效——无论是让一行显示还是隐藏，都无需手动调用：

```go
post.Hidden = false
posts.Save(post) // 包含该行的 list/count 缓存会被刷新
```

如果你的 `KeepItem()` 不依赖任何可变列（例如永远返回 `true`），请显式声明为空：

```go
func (u *User) KeepItem() bool          { return true }
func (u *User) KeepItemFields() []string { return nil }
```

强制检查发生在构造阶段：若模型重写了 `KeepItem()` 却没重写 `KeepItemFields()`，`thing.New[T]` / `thing.Use[T]` 会返回错误。（Go 无法在编译期强制这一点，因此改为在首次构造时快速失败。）

注意：自动失效在单进程内有效。在共享同一个 Redis 缓存的多实例部署下，每个进程只知道自己注册过的缓存 key，因此跨进程失效尚无法保证（已在 `docs/todo/distributed-cache-index.md` 记录）。

#### 自定义 KeepItem 下的 Count 与 CountPrecise

`KeepItem` 在 Go 层执行，无法翻译成 SQL，因此一旦重写它，`Count()` 和 `CountPrecise()` 在大结果集上就会不同：

- `Count()` 在 KeepItem 过滤后的**列表缓存**已预热且未超过列表缓存上限（200）时，从中得出精确的可见条数；当列表未缓存或超过上限时，回退到忽略 `KeepItem` 的 SQL `COUNT`，此时只是近似值（可能比实际可见条数偏大）。
- `CountPrecise()` **始终精确**：应用 `KeepItem` 过滤，使用独立缓存 key，即使结果集超过列表缓存上限也保持精确（需要扫描并加载匹配行，因此在大结果集上开销更高）。

对于没有重写 `KeepItem` 的模型（即默认 `BaseModel` 行为），两个方法等价，都走快速路径。

当大结果集下接受廉价的近似值时用 `Count()`；当必须展示或依据精确可见总数（无论规模大小）时用 `CountPrecise()`。

### Count 和列表使用同一组条件

分页通常需要列表和总数：

```go
result := threads.Where("user_id = ?", userID).Order("updated_at DESC")

page, err := result.Fetch(0, 50)
total, err := result.Count()
```

复用同一个 `CachedResult` 或同一组 `QueryParams`，可以让列表缓存和 count 缓存保持一致。

### 预加载优先使用 Preload

如果只是加载关系模型，优先：

```go
users.
	Where("id IN (?)", ids).
	Preload("Books").
	Fetch(0, len(ids))
```

不要为了拿关系数据直接改成一条大型 JOIN。`Preload` 会让主模型和关系模型分别走 Thing 的读取路径，更利于缓存复用。

## JSON 输出

Thing 提供 `ToJSON` 控制输出字段。它是 `*thing.Thing[T]` 上的方法：

```go
users.ToJSON(user, thing.Include("id", "name"))
users.ToJSON(user, thing.Exclude("email"))
users.ToJSON(user, thing.WithFields("name,profile{avatar},-id"))
```

`WithFields` 支持嵌套字段、排除字段和输出顺序。导出的零参数单返回值方法可以作为虚拟字段显式输出：

```go
func (u *User) FullName() string {
	return u.FirstName + " " + u.LastName
}

users.ToJSON(user, thing.WithFields("first_name,full_name"))
```

## Hooks

可以通过事件监听做校验、审计、派发副作用。

```go
thing.RegisterListener(thing.EventTypeBeforeSave, func(ctx context.Context, eventType thing.EventType, model interface{}, data interface{}) error {
	user, ok := model.(*User)
	if !ok {
		return nil
	}
	if user.Email == "" {
		return errors.New("email is required")
	}
	return nil
})
```

常用事件：

- `EventTypeBeforeSave`
- `EventTypeAfterSave`
- `EventTypeBeforeCreate`
- `EventTypeAfterCreate`
- `EventTypeBeforeDelete`
- `EventTypeAfterDelete`
- `EventTypeBeforeSoftDelete`
- `EventTypeAfterSoftDelete`

`Before*` hook 返回错误会中止对应操作。

注册 listener 的测试应在 cleanup 中调用 `thingtest.ResetListeners()`，避免 hook 泄漏到其他测试用例。

## Raw SQL

复杂只读 SQL 可以复用初始化时创建的 `thing.DBAdapter`：

```go
var stats struct {
	Total int64 `db:"total"`
}
err = db.Get(ctx, &stats, "SELECT COUNT(*) AS total FROM users")
```

也可以从模型入口拿到底层 `*sql.DB`：

```go
sqlDB := users.DB()
```

raw SQL 写入优先使用 `thing.Transaction`、`tx.Exec` 和 `tx.Touch`，这样缓存失效会在事务提交后执行：

```go
err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
	if _, err := tx.Exec("UPDATE users SET status = ? WHERE id = ?", "active", id); err != nil {
		return err
	}
	tx.Touch("users")
	return nil
})
```

如果 raw 写入必须在 `thing.Transaction` 外执行，写入后调用 `thing.InvalidateTableCaches(ctx, "table_name")`。`Thing[T].InvalidateQueryCaches(ctx)` 范围更窄，只删除该模型表已注册的 list/count query cache。

建议：

- 业务高频读优先走 Thing 的 `Query` / `ByID` / `ByIDs`。
- 报表、聚合、一次性后台任务可以走 raw SQL。
- raw SQL 写入必须通过 `tx.Touch` 或表级失效显式声明受影响的表。

## 监控缓存

缓存客户端支持统计时，可以查看 hit/miss：

```go
stats, err := cacheClient.GetCacheStats(ctx)
```

如果某个接口缓存命中率低，优先检查：

- 是否绕过了 `ByID` / `ByIDs` / `Query().Fetch`
- 是否用了 raw `SELECT *`
- 是否把 JOIN / 子查询 / SQL 函数放进了缓存查询
- `WHERE` 是否能被 Thing 解析
- 是否频繁更新了列表排序字段
- 是否把本来可以落成普通列的业务状态藏在复杂表达式里

## 选择建议

| 场景 | 推荐 |
| --- | --- |
| 按主键读单条 | `ByID` |
| 已有一批 ID | `ByIDs` |
| 分页列表 | `Where(...).Order(...).Fetch(offset, limit)` |
| 列表总数 | 同一组条件上的 `Count()` |
| 关联列表 | 先查关联表得到 ID，再 `id IN (?)` 查主模型 |
| 加载关系对象 | `Preload` |
| 报表/聚合/一次性 JOIN 读取 | 通过 `thing.DBAdapter` 或 `*sql.DB` 执行 raw SQL |
| raw SQL 写入 | `thing.Transaction` + `tx.Exec` + `tx.Touch` |
| 高频业务读 | 避免 raw `SELECT *`，回到 Thing 缓存路径 |
