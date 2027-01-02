"""Offline evidence inspection only: no models loaded, network or upstream execution."""
import json
from pathlib import Path

root = Path(__file__).resolve().parent
evidence = json.loads((root / 'smoke-evidence.json').read_text())
counts = evidence['accounting']['denied_generation_prompt_tokens']
reservation = 512
print(json.dumps({
    'evidence_status': evidence['status'],
    'document_prompt_token_counts_measured_by_frozen_tokenizer': counts,
    'prompt_sum_if_all_three_were_executed_not_actual_consumption': sum(counts),
    'maximum_output_reservation_per_document_not_actual_output': reservation,
    'first_two_reserved_combined_tokens': sum(counts[:2]) + 2 * reservation,
    'three_document_reserved_combined_tokens': sum(counts) + len(counts) * reservation,
    'ingestion_phase_cap': 8192,
    'actual_embedding_input_tokens': evidence['accounting']['embedding_input_tokens'],
    'actual_generation_inferences': evidence['accounting']['generation_inferences'],
    'actual_generation_output_tokens': evidence['accounting']['generation_output_tokens'],
    'decoder_failure': [r['error'] for r in evidence['ledger'] if 'constrained JSON' in r.get('error', '')],
    'query_count': evidence['accounting']['query_count'],
}, indent=2))
