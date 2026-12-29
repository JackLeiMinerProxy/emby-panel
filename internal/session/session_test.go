package session

import (
	"testing"
	"time"
)

// TestDestroyByUser M12：改密/禁用后吊销该用户全部会话，保留当前操作会话，不影响他人。
func TestDestroyByUser(t *testing.T) {
	s := NewStore(time.Hour)
	a1 := s.Create("user", 1, "alice")
	a2 := s.Create("user", 1, "alice")
	other := s.Create("user", 2, "bob")
	admin := s.Create("admin", 1, "root") // 同 ID 不同角色不得误伤

	s.DestroyByUser("user", 1, a1.Token)
	if s.Get(a1.Token) == nil {
		t.Fatal("exceptToken 指定的当前会话必须保留")
	}
	if s.Get(a2.Token) != nil {
		t.Fatal("同一用户的其他会话必须被吊销")
	}
	if s.Get(other.Token) == nil || s.Get(admin.Token) == nil {
		t.Fatal("其他用户/管理员会话不得受影响")
	}

	// 空 exceptToken：全部吊销。
	s.DestroyByUser("user", 1, "")
	if s.Get(a1.Token) != nil {
		t.Fatal("空 exceptToken 应吊销该用户全部会话")
	}
	if s.Get(other.Token) == nil {
		t.Fatal("其他用户会话仍不得受影响")
	}
}

// TestGetExpired 过期会话读取即销毁。
func TestGetExpired(t *testing.T) {
	s := NewStore(time.Millisecond)
	sess := s.Create("user", 1, "alice")
	time.Sleep(5 * time.Millisecond)
	if s.Get(sess.Token) != nil {
		t.Fatal("过期会话必须失效")
	}
}
