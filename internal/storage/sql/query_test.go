package sql_test

import (
	"slices"
	"testing"

	sqlstore "ccLoad/internal/storage/sql"
)

/**
 * @brief 条件构建器忽略空条件，保留参数顺序，并仅为非空条件添加前缀。
 * @param t 测试上下文
 */
func TestWhereBuilder_Build(t *testing.T) {
	t.Parallel()

	builder := sqlstore.NewWhereBuilder()
	builder.AddCondition("", 99)
	if clause, args := builder.BuildWithPrefix("WHERE"); clause != "" || len(args) != 0 {
		t.Fatalf("empty conditions = (%q, %v), want empty clause and args", clause, args)
	}

	builder.AddCondition("a = ?", 1)
	builder.AddCondition("b > ?", 2)
	if clause, args := builder.BuildWithPrefix("AND"); clause != "AND a = ? AND b > ?" || !slices.Equal(args, []any{1, 2}) {
		t.Fatalf("built conditions = (%q, %v), want AND a = ? AND b > ? with [1 2]", clause, args)
	}
}
