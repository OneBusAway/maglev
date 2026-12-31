package restapi

import (
	"net/http"

	"golang.org/x/text/language"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

type translator func(lang string, cache *gtfs.TranslationCache)

func (api *RestAPI) translate(w http.ResponseWriter, r *http.Request, translators ...translator) {
	w.Header().Add("Vary", "Accept-Language")

	if len(translators) == 0 {
		return
	}

	lang := r.URL.Query().Get("lang")
	if lang == "" {
		lang = r.Header.Get("Accept-Language")
	}

	tags, _, err := language.ParseAcceptLanguage(lang)
	if err != nil || tags == nil || len(tags) == 0 {
		return
	}

	cache := api.GtfsManager.GetTranslations()

	if cache == nil {
		return
	}

	var matched string
	for _, tag := range tags {
		if _, ok := cache.Languages[tag.String()]; ok {
			matched = tag.String()
			break
		}
		base, _ := tag.Base()
		if _, ok := cache.Languages[base.String()]; ok {
			matched = base.String()
			break
		}
	}

	if matched == "" {
		return
	}

	for _, translator := range translators {
		translator(matched, cache)
	}
}

func translateStops(stops []*models.Stop) translator {
	return func(lang string, cache *gtfs.TranslationCache) {
		for _, stop := range stops {
			if stop == nil {
				continue
			}
			recordID, err := utils.ExtractCodeID(stop.ID)
			if err != nil {
				recordID = stop.ID
			}
			fields := map[string]*string{
				"stop_name":     &stop.Name,
				"tts_stop_name": &stop.TTSStopName,
			}

			idKey := gtfs.TranslationIDKey{
				TableName: "stops",
				RecordID:  recordID,
				SubID:     "",
				Language:  lang,
			}
			translated := cache.IDCache[idKey]

			for fieldName, target := range fields {
				if trans, ok := translated[fieldName]; ok {
					*target = trans
					continue
				}
				if *target == "" {
					continue
				}
				valKey := gtfs.TranslationValKey{
					TableName:  "stops",
					FieldValue: *target,
					Language:   lang,
				}
				if trans, ok := cache.ValueCache[valKey][fieldName]; ok {
					*target = trans
				}
			}
		}
	}
}
