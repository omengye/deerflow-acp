package provider

import "context"

// SkillReview binds private, tool-free review calls to the run that is
// executing skill_manage. A maintenance job owns a separate ledger and
// must never inherit this callback.
type SkillReview func(context.Context, *Text, string, TextRequest) (TextResult, error)

type skillReviewKey struct{}

func WithSkillReview(ctx context.Context, fn SkillReview) context.Context {
	return context.WithValue(ctx, skillReviewKey{}, fn)
}

func SkillReviewFromContext(ctx context.Context) (SkillReview, bool) {
	fn, ok := ctx.Value(skillReviewKey{}).(SkillReview)
	return fn, ok && fn != nil
}
