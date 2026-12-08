import { expect, it, vi } from 'vitest';
import { attachAsyncQuestionDraft, attachAsyncQuestions, questionKey, type AsyncQuestion } from './asyncQuestions.svelte';
import { getToasts } from './toast.svelte';
import { applyTransportGap } from './eventsTransportGap';
import { itemEventQueued, itemEventsSettled } from './itemEventSettlement';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { noteThread } from '../transport/entityIndex';
import { HOME_BACKEND } from '../transport/backendKey';

it('reloads question state after a transport gap only after earlier replay settles', async () => {
  noteThread('question-gap', HOME_BACKEND);
  const list = setBindingMock('ListAsyncQuestions', vi.fn(async () => []));
  const held = attachAsyncQuestions('question-gap');
  try {
    await vi.waitFor(() => expect(held.current).toEqual([]));
    list.mockClear();
    itemEventQueued();
    applyTransportGap({ channel: 'provider:async_questions_changed', seq: 4 });
    expect(list).not.toHaveBeenCalled();
    itemEventsSettled(1);
    await vi.waitFor(() => expect(list).toHaveBeenCalledOnce());
  } finally { held.release(); }
});

it('keeps a submit the computer accepted when storage refuses the draft', async () => {
  noteThread('question-quota', HOME_BACKEND);
  const list = setBindingMock('ListAsyncQuestions', vi.fn(async () => []));
  const submit = setBindingMock('SubmitAsyncAnswers', vi.fn(async () => undefined));
  const setItem = vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
    throw new DOMException('full', 'QuotaExceededError');
  });
  const questions = attachAsyncQuestions('question-quota');
  const held = attachAsyncQuestionDraft('question-quota');
  try {
    await vi.waitFor(() => expect(questions.current).toEqual([]));
    const question = { itemId: 'q', index: 0, state: 'unanswered' } as AsyncQuestion;
    held.draft.answer(questionKey(question), 'yes');
    expect(held.draft.answers[questionKey(question)]).toBe('yes');
    list.mockClear();
    await held.draft.submit([question]);
    expect(submit).toHaveBeenCalledOnce();
    await vi.waitFor(() => expect(list).toHaveBeenCalled());
    expect(held.draft.retrying).toBe(false);
    expect(getToasts().filter(toast => toast.message.includes('could not save your answers'))).toHaveLength(1);
  } finally {
    setItem.mockRestore();
    held.release();
    questions.release();
  }
});
