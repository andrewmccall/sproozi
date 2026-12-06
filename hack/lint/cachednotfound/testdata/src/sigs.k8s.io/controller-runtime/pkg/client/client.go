package client

import "context"

type Object interface{ GetName() string }

type ObjectList interface{ Len() int }

type ObjectKey struct{ Namespace, Name string }

type Reader interface {
	Get(ctx context.Context, key ObjectKey, obj Object) error
	List(ctx context.Context, list ObjectList) error
}

type Writer interface {
	Create(ctx context.Context, obj Object) error
	Delete(ctx context.Context, obj Object) error
}

type Client interface {
	Reader
	Writer
}

type WithWatch interface {
	Client
	Watch() error
}

func IgnoreNotFound(err error) error { return err }
