package analytics

import (
	"fmt"
	"reflect"
	"testing"
)

func setUserId(id string) func(Message) Message      { return setField("UserId", id) }
func setAnonymousId(id string) func(Message) Message { return setField("AnonymousId", id) }

func setField(name, value string) func(Message) Message {
	return func(m Message) Message {
		v := reflect.New(reflect.TypeOf(m)).Elem()
		v.Set(reflect.ValueOf(m))
		v.FieldByName(name).SetString(value)
		return v.Interface().(Message)
	}
}

func TestEnqueueAnonymousId(t *testing.T) {
	const generated = "generated"
	keep := func(m Message) Message { return m }
	removeIds := func(m Message) Message { return setUserId("")(setAnonymousId("")(m)) }

	ids := []struct {
		name, userId, anonymousId, want string
		hook                            func(Message) Message
	}{
		{name: "only userId", userId: "u", want: ""},
		{name: "only anonymousId", anonymousId: "a", want: "a"},
		{name: "only userId with hook", userId: "u", want: "", hook: keep},
		{name: "blank userId", userId: " ", want: generated},
		{name: "blank userId with hook", userId: " ", want: generated, hook: keep},
		{name: "invisible userId", userId: "\u200b", want: generated},
		{name: "invisible userId with hook", userId: "\u200b", want: generated, hook: keep},
		{name: "invisible anonymousId", anonymousId: "\u3164", want: generated},
		{name: "invisible anonymousId with hook", anonymousId: "\u3164", want: generated, hook: keep},
		{name: "neither with hook", want: generated, hook: keep},
		{name: "neither, hook adds userId", want: "", hook: setUserId("u")},
		{name: "only userId, hook sets anonymousId", userId: "u", want: "stable", hook: setAnonymousId("stable")},
		{name: "both, hook removes them", userId: "u", anonymousId: "a", want: generated, hook: removeIds},
	}
	for _, id := range ids {
		for _, msg := range []Message{
			Track{Event: "e", UserId: id.userId, AnonymousId: id.anonymousId},
			Page{UserId: id.userId, AnonymousId: id.anonymousId},
			Screen{UserId: id.userId, AnonymousId: id.anonymousId},
			Group{GroupId: "g", UserId: id.userId, AnonymousId: id.anonymousId},
		} {
			t.Run(id.name+"/"+fmt.Sprintf("%T", msg), func(t *testing.T) {
				r := runHook(t, Config{BeforeEnqueue: id.hook}, msg)
				assertHookSent(t, r, 1)
				got, present := r.wire[0]["anonymousId"].(string)
				switch id.want {
				case generated:
					if len(got) != 36 {
						t.Errorf("anonymousId = %q, want a generated one", got)
					}
				case "":
					if present {
						t.Errorf("anonymousId = %q, want none", got)
					}
				default:
					if got != id.want {
						t.Errorf("anonymousId = %q, want %q", got, id.want)
					}
				}
			})
		}
	}
}

func TestEnqueueWithoutIdsFails(t *testing.T) {
	for _, msg := range []Message{Track{Event: "e"}, Page{}, Screen{}, Group{GroupId: "g"}} {
		t.Run(fmt.Sprintf("%T", msg), func(t *testing.T) {
			r := runHook(t, Config{}, msg)
			if r.err == nil || len(r.wire) != 0 {
				t.Errorf("err = %v, sent = %d, want a validation error and nothing sent", r.err, len(r.wire))
			}
		})
	}
}

func TestBeforeEnqueueSeesNoGeneratedId(t *testing.T) {
	for _, userId := range []string{"", "u"} {
		for _, msg := range []Message{
			Track{Event: "e", UserId: userId}, Page{UserId: userId}, Screen{UserId: userId}, Group{GroupId: "g", UserId: userId},
		} {
			t.Run(fmt.Sprintf("%T/userId=%q", msg, userId), func(t *testing.T) {
				var got string
				r := runHook(t, Config{BeforeEnqueue: func(m Message) Message {
					got = reflect.ValueOf(m).FieldByName("AnonymousId").String()
					return m
				}}, msg)
				assertHookSent(t, r, 1)
				if got != "" {
					t.Errorf("hook saw anonymousId = %q, want none", got)
				}
			})
		}
	}
}

// Failing validation here would send the original event, with its userId.
func TestBeforeEnqueueRemovesUserId(t *testing.T) {
	for _, msg := range []Message{
		Track{Event: "e", UserId: "u"}, Page{UserId: "u"}, Screen{UserId: "u"}, Group{GroupId: "g", UserId: "u"},
	} {
		t.Run(fmt.Sprintf("%T", msg), func(t *testing.T) {
			r := runHook(t, Config{BeforeEnqueue: setUserId("")}, msg)
			assertHookSent(t, r, 1)
			if userId, ok := r.wire[0]["userId"]; ok {
				t.Errorf("userId = %v, want none", userId)
			}
			if id, _ := r.wire[0]["anonymousId"].(string); id == "" {
				t.Error("anonymousId missing, want a generated one")
			}
		})
	}
}
