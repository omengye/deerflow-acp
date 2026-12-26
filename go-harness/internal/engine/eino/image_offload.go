package eino

import (
	"fmt"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Operates on the private pre-hydration clone only. Validate even references
// whose bytes won't cross the provider boundary.
func offloadImages(history []*schema.Message, session string) error {
	if envDisabled("DEERFLOW_MODEL_IMAGE_OFFLOAD") {
		return nil
	}
	type image struct {
		msg, part int
		generated bool
		ref       harness.AssetRef
	}
	var images []image
	lastUser := -1
	var total int64
	seen := map[string]harness.AssetRef{}
	for i, m := range history {
		if m == nil {
			continue
		}
		if realRequest(m) {
			lastUser = i
		}
		add := func(j int, gen bool, ref harness.AssetRef, err error) error {
			if err != nil {
				return err
			}
			if prior, ok := seen[ref.ID]; ok && prior != ref {
				return invalidMedia("conflicting image metadata")
			}
			seen[ref.ID] = ref
			images = append(images, image{i, j, gen, ref})
			total += ref.Size
			return nil
		}
		for j, p := range m.UserInputMultiContent {
			if p.Type == schema.ChatMessagePartTypeImageURL {
				ref, err := validateImagePart(p, session)
				if err = add(j, false, ref, err); err != nil {
					return err
				}
			}
		}
		for j, p := range m.AssistantGenMultiContent {
			if p.Type == schema.ChatMessagePartTypeImageURL {
				ref, err := validateOutputImagePart(p, session)
				if err = add(j, true, ref, err); err != nil {
					return err
				}
			}
		}
	}
	if lastUser < 0 || len(images) <= 8 && total <= harness.MaxInputImageTotalBytes/2 {
		return nil
	}
	request := messageText(history[lastUser])
	kept := 0
	var bytes int64
	for i := len(images) - 1; i >= 0; i-- {
		img := images[i]
		ref := img.ref
		explicit := strings.Contains(request, ref.ID) || ref.Name != "" && strings.Contains(request, ref.Name)
		if img.msg >= lastUser || i == len(images)-1 || explicit || kept < 4 && bytes+ref.Size <= harness.MaxInputImageTotalBytes/2 {
			kept++
			bytes += ref.Size
			continue
		}
		text := fmt.Sprintf("[Earlier image omitted; session asset %s. Re-read it under current permissions before relying on visual details.]", harness.AssetURI(ref))
		msg := history[img.msg]
		if img.generated {
			msg.AssistantGenMultiContent[img.part] = schema.MessageOutputPart{Type: schema.ChatMessagePartTypeText, Text: text}
		} else {
			msg.UserInputMultiContent[img.part] = schema.MessageInputPart{Type: schema.ChatMessagePartTypeText, Text: text}
		}
	}
	return nil
}
